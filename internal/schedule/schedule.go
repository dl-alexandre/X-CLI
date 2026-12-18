package schedule

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type ScheduledTweet struct {
	ID          string    `json:"id"`
	Text        string    `json:"text"`
	Scheduled   time.Time `json:"scheduled"`
	CreatedAt   time.Time `json:"created_at"`
	Status      string    `json:"status"`
	AttemptedAt time.Time `json:"attempted_at,omitempty"`
	PostedAt    time.Time `json:"posted_at,omitempty"`
	LastError   string    `json:"last_error,omitempty"`
}

type ScheduleStore struct {
	filePath string
	tweets   map[string]ScheduledTweet
}

var (
	ErrNotFound          = errors.New("scheduled tweet not found")
	ErrInvalidTime       = errors.New("invalid scheduled time")
	ErrTimeInPast        = errors.New("scheduled time is in the past")
	ErrEmptyText         = errors.New("tweet text cannot be empty")
	ErrAlreadyPosted     = errors.New("tweet already posted")
	ErrAlreadyCancelled  = errors.New("tweet already cancelled")
	ErrDuplicateSchedule = errors.New("an identical post is already scheduled for that time")
	ErrAlreadyAttempted  = errors.New("post has already been attempted and will not be retried automatically")
	ErrStoreLocked       = errors.New("schedule store is busy; retry the command")
)

func NewScheduleStore() (*ScheduleStore, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("get home dir: %w", err)
	}

	schedulePath := filepath.Join(home, ".config", "x-cli", "scheduled.json")
	return NewScheduleStoreAt(schedulePath)
}

func NewScheduleStoreAt(schedulePath string) (*ScheduleStore, error) {
	store := &ScheduleStore{
		filePath: schedulePath,
		tweets:   make(map[string]ScheduledTweet),
	}

	if err := store.load(); err != nil && !os.IsNotExist(err) {
		return nil, err
	}

	return store, nil
}

func (s *ScheduleStore) load() error {
	data, err := os.ReadFile(s.filePath)
	if err != nil {
		return err
	}

	return json.Unmarshal(data, &s.tweets)
}

func (s *ScheduleStore) save() error {
	if err := os.MkdirAll(filepath.Dir(s.filePath), 0700); err != nil {
		return err
	}

	data, err := json.MarshalIndent(s.tweets, "", "  ")
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(s.filePath), ".scheduled-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, s.filePath)
}

func (s *ScheduleStore) Schedule(text string, scheduled time.Time) (*ScheduledTweet, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, ErrEmptyText
	}

	if scheduled.Before(time.Now()) {
		return nil, ErrTimeInPast
	}

	var tweet ScheduledTweet
	err := s.withLock(func() error {
		for _, existing := range s.tweets {
			if existing.Status != "cancelled" && existing.Text == text && existing.Scheduled.Equal(scheduled) {
				return ErrDuplicateSchedule
			}
		}

		id := generateID()
		for s.tweets[id].ID != "" {
			id = generateID()
		}
		now := time.Now()
		tweet = ScheduledTweet{
			ID:        id,
			Text:      text,
			Scheduled: scheduled,
			CreatedAt: now,
			Status:    "pending",
		}
		s.tweets[id] = tweet
		return s.save()
	})
	if err != nil {
		return nil, err
	}
	return &tweet, nil
}

func (s *ScheduleStore) Get(id string) (*ScheduledTweet, error) {
	tweet, exists := s.tweets[id]
	if !exists {
		return nil, ErrNotFound
	}

	return &tweet, nil
}

func (s *ScheduleStore) Cancel(id string) error {
	return s.withLock(func() error {
		tweet, exists := s.tweets[id]
		if !exists {
			return ErrNotFound
		}
		if tweet.Status == "posted" {
			return ErrAlreadyPosted
		}
		if tweet.Status == "cancelled" {
			return ErrAlreadyCancelled
		}
		if tweet.Status != "pending" {
			return ErrAlreadyAttempted
		}
		tweet.Status = "cancelled"
		s.tweets[id] = tweet
		return s.save()
	})
}

func (s *ScheduleStore) MarkPosted(id string) error {
	return s.withLock(func() error {
		tweet, exists := s.tweets[id]
		if !exists {
			return ErrNotFound
		}
		if tweet.Status == "cancelled" {
			return ErrAlreadyCancelled
		}
		if tweet.Status == "posted" {
			return ErrAlreadyPosted
		}
		if tweet.Status != "posting" {
			return ErrAlreadyAttempted
		}
		tweet.Status = "posted"
		tweet.PostedAt = time.Now()
		tweet.LastError = ""
		s.tweets[id] = tweet
		return s.save()
	})
}

// ClaimPosting persists the attempt state before the network request. A later
// invocation will refuse to send the same schedule again, including after a
// timeout where X may have accepted the post but the response was lost.
func (s *ScheduleStore) ClaimPosting(id string) error {
	return s.withLock(func() error {
		tweet, exists := s.tweets[id]
		if !exists {
			return ErrNotFound
		}
		if tweet.Status != "pending" {
			if tweet.Status == "cancelled" {
				return ErrAlreadyCancelled
			}
			if tweet.Status == "posted" {
				return ErrAlreadyPosted
			}
			return ErrAlreadyAttempted
		}
		tweet.Status = "posting"
		tweet.AttemptedAt = time.Now()
		s.tweets[id] = tweet
		return s.save()
	})
}

// MarkUnknown records an ambiguous API outcome. It is intentionally terminal:
// the caller must check the account manually before creating another post.
func (s *ScheduleStore) MarkUnknown(id string, cause error) error {
	return s.withLock(func() error {
		tweet, exists := s.tweets[id]
		if !exists {
			return ErrNotFound
		}
		if tweet.Status != "posting" {
			return ErrAlreadyAttempted
		}
		tweet.Status = "unknown"
		if cause != nil {
			tweet.LastError = cause.Error()
		}
		s.tweets[id] = tweet
		return s.save()
	})
}

func (s *ScheduleStore) withLock(fn func() error) error {
	if s.tweets == nil {
		s.tweets = make(map[string]ScheduledTweet)
	}
	if err := os.MkdirAll(filepath.Dir(s.filePath), 0700); err != nil {
		return err
	}
	lockPath := s.filePath + ".lock"
	if err := os.Mkdir(lockPath, 0700); err != nil {
		if os.IsExist(err) {
			return ErrStoreLocked
		}
		return err
	}
	defer func() { _ = os.Remove(lockPath) }()

	data, err := os.ReadFile(s.filePath)
	if err == nil {
		latest := make(map[string]ScheduledTweet)
		if err := json.Unmarshal(data, &latest); err != nil {
			return err
		}
		s.tweets = latest
	} else if !os.IsNotExist(err) {
		return err
	}
	return fn()
}

func (s *ScheduleStore) List() []ScheduledTweet {
	tweets := make([]ScheduledTweet, 0, len(s.tweets))
	for _, tweet := range s.tweets {
		tweets = append(tweets, tweet)
	}

	sort.Slice(tweets, func(i, j int) bool {
		return tweets[i].Scheduled.Before(tweets[j].Scheduled)
	})

	return tweets
}

func (s *ScheduleStore) ListPending() []ScheduledTweet {
	tweets := make([]ScheduledTweet, 0)
	for _, tweet := range s.tweets {
		if tweet.Status == "pending" {
			tweets = append(tweets, tweet)
		}
	}

	sort.Slice(tweets, func(i, j int) bool {
		return tweets[i].Scheduled.Before(tweets[j].Scheduled)
	})

	return tweets
}

func (s *ScheduleStore) GetDue() []ScheduledTweet {
	now := time.Now()
	tweets := make([]ScheduledTweet, 0)

	for _, tweet := range s.tweets {
		if tweet.Status == "pending" && !tweet.Scheduled.After(now) {
			tweets = append(tweets, tweet)
		}
	}

	sort.Slice(tweets, func(i, j int) bool {
		return tweets[i].Scheduled.Before(tweets[j].Scheduled)
	})

	return tweets
}

func (s *ScheduleStore) Delete(id string) error {
	return s.withLock(func() error {
		tweet, exists := s.tweets[id]
		if !exists {
			return ErrNotFound
		}
		if tweet.Status != "pending" && tweet.Status != "cancelled" {
			return ErrAlreadyAttempted
		}
		delete(s.tweets, id)
		return s.save()
	})
}

func (s *ScheduleStore) Count() int {
	return len(s.tweets)
}

func (s *ScheduleStore) PendingCount() int {
	count := 0
	for _, tweet := range s.tweets {
		if tweet.Status == "pending" {
			count++
		}
	}
	return count
}

func generateID() string {
	var id [16]byte
	if _, err := rand.Read(id[:]); err == nil {
		return hex.EncodeToString(id[:])
	}
	return fmt.Sprintf("%d", time.Now().UnixNano())
}

func ParseTime(input string) (time.Time, error) {
	input = strings.TrimSpace(strings.ToLower(input))

	if t, err := parseAbsoluteTime(input); err == nil {
		return t, nil
	}

	if t, err := parseRelativeTime(input); err == nil {
		return t, nil
	}

	if t, err := parseNaturalTime(input); err == nil {
		return t, nil
	}

	return time.Time{}, ErrInvalidTime
}

func parseAbsoluteTime(input string) (time.Time, error) {
	formats := []string{
		"2006-01-02 15:04",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04",
		"2006-01-02T15:04:05",
		"01/02/2006 15:04",
		"01/02/2006 15:04:05",
		"2006-01-02",
	}

	for _, format := range formats {
		if t, err := time.Parse(format, input); err == nil {
			return t, nil
		}
	}

	return time.Time{}, ErrInvalidTime
}

func parseRelativeTime(input string) (time.Time, error) {
	now := time.Now()

	patterns := []struct {
		regex   *regexp.Regexp
		handler func(matches []string) (time.Time, error)
	}{
		{
			regex: regexp.MustCompile(`^in\s+(\d+)\s+(second|seconds|minute|minutes|hour|hours|day|days|week|weeks)$`),
			handler: func(matches []string) (time.Time, error) {
				amount, _ := strconv.Atoi(matches[1])
				unit := matches[2]

				switch {
				case strings.HasPrefix(unit, "second"):
					return now.Add(time.Duration(amount) * time.Second), nil
				case strings.HasPrefix(unit, "minute"):
					return now.Add(time.Duration(amount) * time.Minute), nil
				case strings.HasPrefix(unit, "hour"):
					return now.Add(time.Duration(amount) * time.Hour), nil
				case strings.HasPrefix(unit, "day"):
					return now.AddDate(0, 0, amount), nil
				case strings.HasPrefix(unit, "week"):
					return now.AddDate(0, 0, amount*7), nil
				}
				return time.Time{}, ErrInvalidTime
			},
		},
		{
			regex: regexp.MustCompile(`^(\d+)\s+(second|seconds|minute|minutes|hour|hours|day|days|week|weeks)\s+from\s+now$`),
			handler: func(matches []string) (time.Time, error) {
				amount, _ := strconv.Atoi(matches[1])
				unit := matches[2]

				switch {
				case strings.HasPrefix(unit, "second"):
					return now.Add(time.Duration(amount) * time.Second), nil
				case strings.HasPrefix(unit, "minute"):
					return now.Add(time.Duration(amount) * time.Minute), nil
				case strings.HasPrefix(unit, "hour"):
					return now.Add(time.Duration(amount) * time.Hour), nil
				case strings.HasPrefix(unit, "day"):
					return now.AddDate(0, 0, amount), nil
				case strings.HasPrefix(unit, "week"):
					return now.AddDate(0, 0, amount*7), nil
				}
				return time.Time{}, ErrInvalidTime
			},
		},
	}

	for _, pattern := range patterns {
		if matches := pattern.regex.FindStringSubmatch(input); matches != nil {
			return pattern.handler(matches)
		}
	}

	return time.Time{}, ErrInvalidTime
}

func parseNaturalTime(input string) (time.Time, error) {
	now := time.Now()

	if input == "now" {
		return now, nil
	}

	if input == "tomorrow" {
		return now.AddDate(0, 0, 1), nil
	}

	tomorrowPattern := regexp.MustCompile(`^tomorrow\s+at\s+(\d{1,2})(?::(\d{2}))?\s*(am|pm)?$`)
	if matches := tomorrowPattern.FindStringSubmatch(input); matches != nil {
		hour, _ := strconv.Atoi(matches[1])
		minute := 0
		if matches[2] != "" {
			minute, _ = strconv.Atoi(matches[2])
		}
		ampm := matches[3]

		if ampm == "pm" && hour < 12 {
			hour += 12
		} else if ampm == "am" && hour == 12 {
			hour = 0
		} else if ampm == "" && hour < 8 {
			hour += 12
		}

		tomorrow := now.AddDate(0, 0, 1)
		return time.Date(tomorrow.Year(), tomorrow.Month(), tomorrow.Day(), hour, minute, 0, 0, now.Location()), nil
	}

	todayPattern := regexp.MustCompile(`^today\s+at\s+(\d{1,2})(?::(\d{2}))?\s*(am|pm)?$`)
	if matches := todayPattern.FindStringSubmatch(input); matches != nil {
		hour, _ := strconv.Atoi(matches[1])
		minute := 0
		if matches[2] != "" {
			minute, _ = strconv.Atoi(matches[2])
		}
		ampm := matches[3]

		if ampm == "pm" && hour < 12 {
			hour += 12
		} else if ampm == "am" && hour == 12 {
			hour = 0
		} else if ampm == "" && hour < 8 {
			hour += 12
		}

		return time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, now.Location()), nil
	}

	atPattern := regexp.MustCompile(`^at\s+(\d{1,2})(?::(\d{2}))?\s*(am|pm)?$`)
	if matches := atPattern.FindStringSubmatch(input); matches != nil {
		hour, _ := strconv.Atoi(matches[1])
		minute := 0
		if matches[2] != "" {
			minute, _ = strconv.Atoi(matches[2])
		}
		ampm := matches[3]

		if ampm == "pm" && hour < 12 {
			hour += 12
		} else if ampm == "am" && hour == 12 {
			hour = 0
		} else if ampm == "" && hour < 8 {
			hour += 12
		}

		result := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, now.Location())
		if result.Before(now) {
			result = result.AddDate(0, 0, 1)
		}
		return result, nil
	}

	nextDayPattern := regexp.MustCompile(`^next\s+(monday|tuesday|wednesday|thursday|friday|saturday|sunday)$`)
	if matches := nextDayPattern.FindStringSubmatch(input); matches != nil {
		targetDay := dayNameToWeekday(matches[1])
		daysUntil := int((targetDay - now.Weekday() + 7) % 7)
		if daysUntil == 0 {
			daysUntil = 7
		}
		return now.AddDate(0, 0, daysUntil), nil
	}

	return time.Time{}, ErrInvalidTime
}

func dayNameToWeekday(name string) time.Weekday {
	switch name {
	case "sunday":
		return time.Sunday
	case "monday":
		return time.Monday
	case "tuesday":
		return time.Tuesday
	case "wednesday":
		return time.Wednesday
	case "thursday":
		return time.Thursday
	case "friday":
		return time.Friday
	case "saturday":
		return time.Saturday
	}
	return time.Sunday
}

func FormatTimeRemaining(scheduled time.Time) string {
	now := time.Now()
	if scheduled.Before(now) {
		return "due now"
	}

	duration := scheduled.Sub(now)

	if duration < time.Minute {
		return fmt.Sprintf("in %d seconds", int(duration.Seconds()))
	}

	if duration < time.Hour {
		minutes := int(duration.Minutes())
		if minutes == 1 {
			return "in 1 minute"
		}
		return fmt.Sprintf("in %d minutes", minutes)
	}

	if duration < 24*time.Hour {
		hours := int(duration.Hours())
		if hours == 1 {
			return "in 1 hour"
		}
		return fmt.Sprintf("in %d hours", hours)
	}

	days := int(duration.Hours() / 24)
	if days == 1 {
		return "in 1 day"
	}
	return fmt.Sprintf("in %d days", days)
}
