package swarm

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/stillpluto/swarx/internal/protocol"
)

// Only a lead revision steers the current turn. The board holds the actual
// instructions, so concurrent signals can coalesce without losing messages.
func (r *workerRunner) revise() {
	select {
	case r.revisionCh <- struct{}{}:
	default:
	}
}

// Wait for all reported tool calls, including parallel calls, to finish before
// interrupting a driver that only supports one outstanding prompt.
func (r *workerRunner) trackTool(ev protocol.WorkerActivityEvent) {
	id, _ := ev.Data["tool_call_id"].(string)
	if id == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch ev.Data["status"] {
	case "completed", "failed", "cancelled":
		delete(r.tools, id)
		if len(r.tools) == 0 && r.revisionWaiting {
			r.revisionWaiting = false
			r.revise()
		}
	default:
		if r.tools == nil {
			r.tools = make(map[string]bool)
		}
		r.tools[id] = true
	}
}

type steeringSession interface {
	Steer(context.Context, string) (bool, error)
}

// Keep one prompt in flight. A native driver acknowledges the update during
// that prompt. Otherwise drain just the current turn and continue in the same
// session. No cursor is marked processed until the final prompt succeeds.
func (r *workerRunner) prompt(sess WorkerSession, text string, through int64) (int64, error) {
	for text != "" {
		next, err := r.runTurn(sess, text, &through)
		if err != nil {
			return through, err
		}
		text = next
	}
	return through, nil
}

// A nonempty return value continues an interrupted turn once the driver has
// settled. The original brief is already in the session.
func (r *workerRunner) runTurn(sess WorkerSession, text string, through *int64) (string, error) {
	ctx, cancel := context.WithCancel(r.ctx)
	done := make(chan struct{})
	var promptErr error
	go func() {
		_, promptErr = sess.Prompt(ctx, text)
		close(done)
	}()
	defer func() {
		cancel()
		<-done
		r.mu.Lock()
		clear(r.tools)
		r.revisionWaiting = false
		r.mu.Unlock()
	}()

	for {
		select {
		case <-done:
			return "", promptErr
		case <-r.revisionCh:
		}

		// Read in board order, including any notes queued before the revision.
		posts, err := r.coord.store.ListUnprocessedAddressedPosts(ctx, r.taskID, r.workerID)
		if err != nil {
			return "", err
		}
		for len(posts) > 0 && posts[0].Seq <= *through {
			posts = posts[1:]
		}
		if !slices.ContainsFunc(posts, func(p protocol.BoardPost) bool { return p.Kind == protocol.PostRevision }) {
			continue
		}

		update := formatPostsForPrompt(posts)
		err = errors.ErrUnsupported
		if s, ok := sess.(steeringSession); ok {
			var injected bool
			injected, err = s.Steer(ctx, update)
			if err == nil && !injected {
				// No turn can accept the input. Preserve the board cursor and
				// let the normal prompt loop deliver it after this turn.
				continue
			}
		}
		resume := errors.Is(err, errors.ErrUnsupported)
		if resume {
			r.mu.Lock()
			r.revisionWaiting = len(r.tools) > 0
			if r.revisionWaiting {
				r.mu.Unlock()
				continue
			}
			cancel()
			r.mu.Unlock()
			<-done
			if promptErr != nil && !errors.Is(promptErr, context.Canceled) {
				return "", promptErr
			}
		} else if err != nil {
			return "", fmt.Errorf("steering worker: %w", err)
		}
		*through = posts[len(posts)-1].Seq
		if _, err := r.coord.store.MarkRead(r.ctx, r.taskID, r.workerID, *through); err != nil {
			return "", err
		}
		if resume {
			return update, nil
		}
	}
}
