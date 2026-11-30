package hydrion

import (
	"errors"
	"slices"
	"strings"
	"sync"
)

// turnQueue holds thread-safe mid-turn steering messages and post-turn follow-up prompts.
type turnQueue struct {
	mu       sync.Mutex
	steering []string
	followUp []string
}

func (q *turnQueue) enqueueSteering(text string) error {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return errors.New("hydrion: steering message is empty")
	}
	q.mu.Lock()
	q.steering = append(q.steering, trimmed)
	q.mu.Unlock()
	return nil
}

func (q *turnQueue) enqueueFollowUp(text string) error {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return errors.New("hydrion: follow-up prompt is empty")
	}
	q.mu.Lock()
	q.followUp = append(q.followUp, trimmed)
	q.mu.Unlock()
	return nil
}

func (q *turnQueue) drainSteering() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.steering) == 0 {
		return nil
	}
	out := q.steering
	q.steering = nil
	return out
}

func (q *turnQueue) dequeueFollowUp() (string, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.followUp) == 0 {
		return "", false
	}
	next := q.followUp[0]
	if len(q.followUp) == 1 {
		q.followUp = nil
	} else {
		q.followUp = q.followUp[1:]
	}
	return next, true
}

func (q *turnQueue) pendingSteering() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.steering)
}

func (q *turnQueue) hasSteering() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.steering) > 0
}

func (q *turnQueue) pendingFollowUp() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.followUp)
}

func (q *turnQueue) clear() (steering, followUp []string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.steering) > 0 {
		steering = slices.Clone(q.steering)
		q.steering = nil
	}
	if len(q.followUp) > 0 {
		followUp = slices.Clone(q.followUp)
		q.followUp = nil
	}
	return steering, followUp
}

// Steer queues a mid-turn course-correction message delivered inside the active
// inner loop before the next model step (or before an idle turn concludes).
func (s *Session) Steer(text string) error {
	return s.queue.enqueueSteering(text)
}

// FollowUp queues a follow-up prompt executed only after the active inner loop
// settles with no remaining tool calls or steering messages.
func (s *Session) FollowUp(text string) error {
	return s.queue.enqueueFollowUp(text)
}

// ClearQueue atomically drains all queued steering and follow-up messages,
// returning the cleared steering and follow-up slices in FIFO order.
func (s *Session) ClearQueue() (steering, followUp []string) {
	if s == nil {
		return nil, nil
	}
	return s.queue.clear()
}

// PendingSteering returns the number of queued steering messages not yet consumed.
func (s *Session) PendingSteering() int {
	return s.queue.pendingSteering()
}

// PendingFollowUp returns the number of queued follow-up prompts waiting to run.
func (s *Session) PendingFollowUp() int {
	return s.queue.pendingFollowUp()
}
