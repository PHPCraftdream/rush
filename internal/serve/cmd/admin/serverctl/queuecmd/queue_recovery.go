package queuecmd

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/queue"
	"github.com/PHPCraftdream/rush/internal/store/message"
)

// acquireQueueLock is acquireSpawnLock that says why it is waiting.
func acquireQueueLock(w io.Writer, path string) (func(), error) {
	notice := time.AfterFunc(200*time.Millisecond, func() {
		fmt.Fprintf(w, "another `queue run` holds %s; waiting for it to finish\n", path)
	})
	defer notice.Stop()
	return acquireSpawnLock(path)
}

// promptStored reports whether the task's session already holds its prompt, so
// a reclaimed run continues instead of receiving the request twice.
func promptStored(messages message.Service) func(context.Context, queue.Task) bool {
	return func(ctx context.Context, task queue.Task) bool {
		prompt := strings.TrimSpace(task.Prompt)
		if prompt == "" {
			return false
		}
		stored, err := messages.ListUserMessages(ctx, task.RunSessionID())
		if err != nil {
			slog.Warn("queue: cannot read the reclaimed task's session; sending the prompt again", "task", task.ID, "error", err)
			return false
		}
		for _, m := range stored {
			// The run appends hints to the prompt, hence Contains.
			if m.CreatedAt >= task.CreatedAt && strings.Contains(m.Content().Text, prompt) {
				return true
			}
		}
		return false
	}
}
