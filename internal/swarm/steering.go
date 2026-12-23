package swarm

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/stillpluto/swarx/internal/protocol"
)

// Only a lead revision or directed progress steers the current turn.
func steersWorker(p protocol.BoardPost, workerName string) bool {
	return p.AuthorID == protocol.MemberLead && slices.Contains(p.Recipients, workerName) &&
		(p.Kind == protocol.PostRevision || p.Kind == protocol.PostProgress && !slices.Contains(p.Recipients, protocol.MemberAll))
}

// The board holds the actual instructions, so concurrent signals can coalesce
// without losing messages.
func (r *workerRunner) steer() {
	select {
	case r.steerCh <- struct{}{}:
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
			r.steer()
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
// that prompt. Without native steering, only a revision can interrupt and
// continue in the same session. No cursor is marked processed until the final
// prompt succeeds.
func (r *workerRunner) prompt(sess WorkerSession, text string, through int64) (int64, bool, error) {
	var normal bool
	for text != "" {
		next, completed, err := r.runTurn(sess, text, &through)
		if err != nil {
			return through, false, err
		}
		text, normal = next, completed
	}
	return through, normal, nil
}

// A nonempty return value continues an interrupted turn once the driver has
// settled. The original brief is already in the session.
func (r *workerRunner) runTurn(sess WorkerSession, text string, through *int64) (string, bool, error) {
	ctx, cancel := context.WithCancel(r.ctx)
	done := make(chan struct{})
	var result TurnResult
	var promptErr error
	go func() {
		result, promptErr = sess.Prompt(ctx, text)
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
			return "", result.StopReason == "end_turn" || result.StopReason == "stop", promptErr
		case <-r.steerCh:
		}

		// Read in board order, including notes queued before a steering update.
		posts, err := r.coord.store.ListUnprocessedAddressedPosts(ctx, r.taskID, r.workerID)
		if err != nil {
			// The signal alone does not authorize interrupting this turn.
			<-done
			return "", false, err
		}
		for len(posts) > 0 && posts[0].Seq <= *through {
			posts = posts[1:]
		}
		// Keep a contiguous board prefix so advancing the cursor cannot lose
		// intervening posts. Messages after the last update stay queued.
		for len(posts) > 0 && !steersWorker(posts[len(posts)-1], r.name) {
			posts = posts[:len(posts)-1]
		}
		if len(posts) == 0 {
			continue
		}
		revision := slices.ContainsFunc(posts, func(p protocol.BoardPost) bool { return p.Kind == protocol.PostRevision })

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
			if !revision {
				// Ordinary progress cannot interrupt a driver without native steering.
				continue
			}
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
				return "", false, promptErr
			}
		} else if err != nil {
			if !revision {
				// Delivery is uncertain. Do not resend or interrupt the original
				// prompt on account of an ordinary message.
				<-done
				// Do not classify uncertain delivery as a quota stop (which
				// allows automatic revival), or as a silent cancellation.
				return "", false, protocol.Errorf(protocol.ErrDriverUnavailable, "steering worker: %v", errors.Join(err, promptErr))
			}
			return "", false, fmt.Errorf("steering worker: %w", err)
		}
		*through = posts[len(posts)-1].Seq
		if _, err := r.coord.store.MarkRead(r.ctx, r.taskID, r.workerID, *through); err != nil {
			if !revision {
				<-done
			}
			return "", false, err
		}
		if resume {
			return update, false, nil
		}
	}
}
