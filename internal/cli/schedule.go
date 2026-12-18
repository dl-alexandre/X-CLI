package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/dl-alexandre/X-CLI/internal/schedule"
)

type ScheduleCmd struct {
	Save   ScheduleSaveCmd   `cmd:"" help:"Schedule a post for later manual publishing"`
	List   ScheduleListCmd   `cmd:"" help:"List locally scheduled posts"`
	Cancel ScheduleCancelCmd `cmd:"" help:"Cancel a locally scheduled post"`
	Post   SchedulePostCmd   `cmd:"" help:"Preview or explicitly publish one scheduled post"`
	Run    ScheduleRunCmd    `cmd:"" help:"Preview or explicitly publish posts that are due"`
}

type ScheduleSaveCmd struct {
	Text string `arg:"" help:"Post text to schedule locally"`
	Time string `help:"Scheduled time (e.g., '2026-12-18 09:00', 'tomorrow at 9am', 'in 2 hours')"`
}

func (c *ScheduleSaveCmd) Run(globals *Globals) error {
	store, err := scheduleStore(globals)
	if err != nil {
		return fmt.Errorf("schedule store: %w", err)
	}

	scheduledTime, err := schedule.ParseTime(c.Time)
	if err != nil {
		return fmt.Errorf("parse time: %w", err)
	}

	tweet, err := store.Schedule(c.Text, scheduledTime)
	if err != nil {
		return fmt.Errorf("schedule post: %w", err)
	}

	fmt.Println("Saved locally. No post was sent to X.")
	fmt.Printf("  ID: %s\n", tweet.ID)
	fmt.Printf("  Scheduled for: %s\n", tweet.Scheduled.Format("2006-01-02 15:04:05 MST"))
	fmt.Printf("  Time until posting: %s\n", schedule.FormatTimeRemaining(tweet.Scheduled))
	return nil
}

type ScheduleListCmd struct {
	All bool `help:"Show all scheduled posts including attempted, posted, and cancelled"`
}

func (c *ScheduleListCmd) Run(globals *Globals) error {
	store, err := scheduleStore(globals)
	if err != nil {
		return fmt.Errorf("schedule store: %w", err)
	}

	var tweets []schedule.ScheduledTweet
	if c.All {
		tweets = store.List()
	} else {
		tweets = store.ListPending()
	}

	if len(tweets) == 0 {
		fmt.Println("No scheduled posts.")
		return nil
	}

	fmt.Printf("Local scheduled posts (%d):\n\n", len(tweets))
	for i, tweet := range tweets {
		statusIcon := "⏳"
		switch tweet.Status {
		case "posted":
			statusIcon = "✓"
		case "cancelled":
			statusIcon = "✗"
		case "posting", "unknown":
			statusIcon = "!"
		}

		fmt.Printf("%d. [%s] %s %s\n", i+1, tweet.ID, statusIcon, truncateScheduleText(tweet.Text, 50))
		fmt.Printf("   Scheduled: %s", tweet.Scheduled.Format("2006-01-02 15:04 MST"))
		if tweet.Status == "pending" {
			fmt.Printf(" (%s)", schedule.FormatTimeRemaining(tweet.Scheduled))
		} else {
			fmt.Printf(" [%s]", tweet.Status)
		}
		fmt.Println()
		if tweet.LastError != "" {
			fmt.Printf("   Last error: %s\n", tweet.LastError)
		}
		fmt.Printf("   Created: %s\n\n", tweet.CreatedAt.Format("2006-01-02 15:04 MST"))
	}
	return nil
}

type ScheduleCancelCmd struct {
	ID string `arg:"" help:"ID of the local scheduled post to cancel"`
}

func (c *ScheduleCancelCmd) Run(globals *Globals) error {
	store, err := scheduleStore(globals)
	if err != nil {
		return fmt.Errorf("schedule store: %w", err)
	}

	tweet, err := store.Get(c.ID)
	if err != nil {
		return fmt.Errorf("get scheduled post: %w", err)
	}
	if err := store.Cancel(c.ID); err != nil {
		return fmt.Errorf("cancel scheduled post: %w", err)
	}

	fmt.Printf("Local scheduled post cancelled: %s\n", c.ID)
	fmt.Printf("  Text: %s\n", truncateScheduleText(tweet.Text, 60))
	fmt.Printf("  Was scheduled for: %s\n", tweet.Scheduled.Format("2006-01-02 15:04 MST"))
	return nil
}

type SchedulePostCmd struct {
	ID      string `arg:"" help:"ID of the local scheduled post"`
	Execute bool   `help:"Submit this post to X. Required to make a network write" name:"execute"`
}

func (c *SchedulePostCmd) Run(globals *Globals) error {
	store, err := scheduleStore(globals)
	if err != nil {
		return fmt.Errorf("schedule store: %w", err)
	}
	tweet, err := store.Get(c.ID)
	if err != nil {
		return fmt.Errorf("get scheduled post: %w", err)
	}
	if !c.Execute {
		printSchedulePreview(tweet)
		return nil
	}
	return executeScheduledPost(store, globals, tweet)
}

type ScheduleRunCmd struct {
	Execute bool `help:"Submit due posts to X. Required to make network writes" name:"execute"`
}

func (c *ScheduleRunCmd) Run(globals *Globals) error {
	store, err := scheduleStore(globals)
	if err != nil {
		return fmt.Errorf("schedule store: %w", err)
	}
	due := store.GetDue()
	if len(due) == 0 {
		fmt.Println("No due scheduled posts.")
		return nil
	}
	if !c.Execute {
		fmt.Printf("Due post preview (%d). No posts were sent to X.\n", len(due))
		for _, tweet := range due {
			printSchedulePreview(&tweet)
		}
		return nil
	}
	if globals.Client == nil {
		return errors.New("X client is not initialized")
	}
	for _, tweet := range due {
		if err := executeScheduledPost(store, globals, &tweet); err != nil {
			return fmt.Errorf("publish scheduled post %s: %w", tweet.ID, err)
		}
	}
	return nil
}

func scheduleStore(globals *Globals) (*schedule.ScheduleStore, error) {
	if globals.schedulePath != "" {
		return schedule.NewScheduleStoreAt(globals.schedulePath)
	}
	return schedule.NewScheduleStore()
}

func executeScheduledPost(store *schedule.ScheduleStore, globals *Globals, tweet *schedule.ScheduledTweet) error {
	if globals.Client == nil {
		return errors.New("X client is not initialized")
	}
	if err := store.ClaimPosting(tweet.ID); err != nil {
		return fmt.Errorf("claim post attempt: %w", err)
	}

	result, err := globals.Client.CreatePost(tweet.Text)
	if err != nil {
		if markErr := store.MarkUnknown(tweet.ID, err); markErr != nil {
			return fmt.Errorf("post request failed (%v); could not persist its uncertain outcome (%w)", err, markErr)
		}
		return fmt.Errorf("post outcome is uncertain; it will not be retried automatically: %w", err)
	}

	if err := store.MarkPosted(tweet.ID); err != nil {
		return fmt.Errorf("post succeeded but its local status could not be saved; it will not be retried automatically: %w", err)
	}
	fmt.Printf("Scheduled post published: %s\n", tweet.ID)
	return globals.Printer("").PrintActionResult(result)
}

func printSchedulePreview(tweet *schedule.ScheduledTweet) {
	fmt.Printf("Post preview [%s]\n", tweet.ID)
	fmt.Printf("  Scheduled: %s\n", tweet.Scheduled.Format("2006-01-02 15:04:05 MST"))
	fmt.Printf("  Text: %s\n", tweet.Text)
	fmt.Println("  No post was sent. Add --execute to submit it to X.")
}

func truncateScheduleText(text string, maxLen int) string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) <= maxLen {
		return string(runes)
	}
	return string(runes[:maxLen-3]) + "..."
}
