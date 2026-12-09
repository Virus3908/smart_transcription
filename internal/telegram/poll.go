package telegram

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

const (
	pollBatchSize = 32
	parallelChats = 4
	pollInterval  = 250 * time.Millisecond
)

type pollResult struct {
	updates []update
	err     error
}

type queuedUpdate struct {
	update
	started bool
	done    bool
}

// The polling loop owns the pending updates, active chats, and offset.
type pollQueue struct {
	offset    int64
	pending   []*queuedUpdate
	known     map[int64]bool
	active    map[int64]bool
	completed chan *queuedUpdate
	workers   sync.WaitGroup
}

func (b *Bot) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	queue := pollQueue{
		known:     make(map[int64]bool),
		active:    make(map[int64]bool),
		completed: make(chan *queuedUpdate, parallelChats),
	}
	defer func() {
		cancel()
		queue.workers.Wait()
	}()

	results := make(chan pollResult, 1)
	var polling <-chan pollResult
	var nextPoll, retryAfter time.Time
	timer := time.NewTimer(0)
	defer timer.Stop()

	for ctx.Err() == nil {
		for len(queue.completed) > 0 {
			queue.finish(<-queue.completed)
		}
		if queue.advanceOffset() {
			nextPoll = time.Time{}
		}
		queue.start(ctx, b)

		var pollReady <-chan time.Time
		if polling == nil && len(queue.pending) < pollBatchSize {
			delay := max(time.Until(nextPoll), time.Until(retryAfter))
			if delay > 0 {
				timer.Reset(delay)
				pollReady = timer.C
			} else {
				polling = results
				queue.workers.Add(1)
				go func(offset int64) {
					defer queue.workers.Done()
					results <- b.poll(ctx, offset)
				}(queue.offset)
			}
		}

		select {
		case <-ctx.Done():
			return nil
		case <-pollReady:
		case completed := <-queue.completed:
			queue.finish(completed)
		case result := <-polling:
			polling = nil
			if ctx.Err() != nil {
				return nil
			}
			if result.err != nil {
				delay := 2 * time.Second
				var apiErr *apiError
				if errors.As(result.err, &apiErr) {
					switch apiErr.code {
					case 401, 404, 409:
						return result.err
					}
					if apiErr.retryAfter > 0 {
						delay = time.Duration(apiErr.retryAfter) * time.Second
					}
				}
				b.log.Warn("telegram polling failed", "error", result.err.Error())
				retryAfter = time.Now().Add(delay)
				continue
			}
			queue.add(result.updates)
			if len(queue.pending) > 0 {
				// Telegram can immediately return the unfinished updates again.
				nextPoll = time.Now().Add(pollInterval)
			}
		}
	}
	return nil
}

func (b *Bot) poll(ctx context.Context, offset int64) pollResult {
	params := struct {
		Offset  int64    `json:"offset"`
		Limit   int      `json:"limit"`
		Timeout int      `json:"timeout"`
		Allowed []string `json:"allowed_updates"`
	}{Offset: offset, Limit: pollBatchSize, Timeout: 25, Allowed: []string{"message"}}
	var result pollResult
	result.err = b.api.call(ctx, "getUpdates", params, &result.updates)
	return result
}

func (q *pollQueue) add(updates []update) {
	slices.SortFunc(updates, func(a, b update) int { return cmp.Compare(a.ID, b.ID) })
	for _, update := range updates {
		if len(q.pending) == pollBatchSize {
			break
		}
		if update.ID < q.offset || q.known[update.ID] {
			continue
		}
		q.known[update.ID] = true
		q.pending = append(q.pending, &queuedUpdate{update: update, done: update.Message == nil})
	}
}

func (q *pollQueue) advanceOffset() bool {
	// Telegram confirms every update below the requested offset.
	previous := q.offset
	for len(q.pending) > 0 && q.pending[0].done {
		first := q.pending[0]
		q.offset = first.ID + 1
		delete(q.known, first.ID)
		q.pending[0] = nil
		q.pending = q.pending[1:]
	}
	return previous != q.offset
}

func (q *pollQueue) finish(completed *queuedUpdate) {
	completed.done = true
	delete(q.active, completed.Message.Chat.ID)
}

func (q *pollQueue) start(ctx context.Context, b *Bot) {
	for _, pending := range q.pending {
		if len(q.active) == parallelChats || ctx.Err() != nil {
			break
		}
		if pending.done || pending.started || q.active[pending.Message.Chat.ID] {
			continue
		}
		pending.started = true
		q.active[pending.Message.Chat.ID] = true
		q.workers.Add(1)
		go func() {
			defer q.workers.Done()
			if ctx.Err() == nil {
				b.handle(ctx, pending.Message)
			}
			q.completed <- pending
		}()
	}
}
