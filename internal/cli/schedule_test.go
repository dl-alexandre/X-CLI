package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alecthomas/kong"
	"github.com/dl-alexandre/X-CLI/internal/schedule"
)

func TestScheduleCommandsRegisterWithKong(t *testing.T) {
	var commandLine CLI
	if _, err := kong.New(&commandLine, kong.Name("x")); err != nil {
		t.Fatalf("Kong command registration failed: %v", err)
	}
}

func TestSchedulePostDefaultsToLocalPreview(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scheduled.json")
	store, err := schedule.NewScheduleStoreAt(path)
	if err != nil {
		t.Fatal(err)
	}
	tweet, err := store.Schedule("fixture: do not post", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	cmd := &SchedulePostCmd{ID: tweet.ID}
	if err := cmd.Run(&Globals{schedulePath: path}); err != nil {
		t.Fatalf("preview Run() error = %v", err)
	}

	loaded, err := schedule.NewScheduleStoreAt(path)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := loaded.Get(tweet.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != "pending" {
		t.Fatalf("preview changed status to %q, want pending", stored.Status)
	}
}

func TestScheduleRunPreviewDoesNotSubmitDuePosts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scheduled.json")
	tweet := schedule.ScheduledTweet{
		ID:        "fixture-1",
		Text:      "fixture only",
		Scheduled: time.Now().Add(-time.Minute),
		CreatedAt: time.Now().Add(-time.Hour),
		Status:    "pending",
	}
	data, err := json.Marshal(map[string]schedule.ScheduledTweet{tweet.ID: tweet})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}

	if err := (&ScheduleRunCmd{}).Run(&Globals{schedulePath: path}); err != nil {
		t.Fatalf("preview Run() error = %v", err)
	}
	loaded, err := schedule.NewScheduleStoreAt(path)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := loaded.Get(tweet.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != "pending" {
		t.Fatalf("preview changed status to %q, want pending", stored.Status)
	}
}

func TestScheduleExecutionRequiresInitializedClientBeforeClaim(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scheduled.json")
	store, err := schedule.NewScheduleStoreAt(path)
	if err != nil {
		t.Fatal(err)
	}
	tweet, err := store.Schedule("fixture only", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	cmd := &SchedulePostCmd{ID: tweet.ID, Execute: true}
	if err := cmd.Run(&Globals{schedulePath: path}); err == nil {
		t.Fatal("Run() error = nil, want missing client error")
	}
	loaded, err := schedule.NewScheduleStoreAt(path)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := loaded.Get(tweet.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != "pending" {
		t.Fatalf("missing client changed status to %q, want pending", stored.Status)
	}
}
