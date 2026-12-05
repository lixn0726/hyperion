package hyperion

import (
	"errors"
	"strings"
	"sync"

	"hyperion/model"
)

type queuedInput struct {
	text   string
	blocks []model.Block
}

// turnQueue holds thread-safe mid-turn steering messages and post-turn follow-up prompts.
type turnQueue struct {
	mu       sync.Mutex
	steering []queuedInput
	followUp []queuedInput
}

func (q *turnQueue) enqueueSteering(text string) error {
	return q.enqueueSteeringBlocks(text, nil)
}

func (q *turnQueue) enqueueSteeringBlocks(text string, extraBlocks []model.Block) error {
	trimmed := strings.TrimSpace(text)
	cleaned := sanitizeExtraUserBlocks(extraBlocks)
	if trimmed == "" && !hasValidImageBlock(cleaned) {
		return errors.New("hyperion: steering message is empty")
	}
	q.mu.Lock()
	q.steering = append(q.steering, queuedInput{text: trimmed, blocks: cleaned})
	q.mu.Unlock()
	return nil
}

func (q *turnQueue) enqueueFollowUp(text string) error {
	return q.enqueueFollowUpBlocks(text, nil)
}

func (q *turnQueue) enqueueFollowUpBlocks(text string, extraBlocks []model.Block) error {
	trimmed := strings.TrimSpace(text)
	cleaned := sanitizeExtraUserBlocks(extraBlocks)
	if trimmed == "" && !hasValidImageBlock(cleaned) {
		return errors.New("hyperion: follow-up prompt is empty")
	}
	q.mu.Lock()
	q.followUp = append(q.followUp, queuedInput{text: trimmed, blocks: cleaned})
	q.mu.Unlock()
	return nil
}

func (q *turnQueue) drainSteeringItems() []queuedInput {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.steering) == 0 {
		return nil
	}
	out := q.steering
	q.steering = nil
	return out
}

func (q *turnQueue) dequeueFollowUpItem() (queuedInput, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.followUp) == 0 {
		return queuedInput{}, false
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
		steering = make([]string, len(q.steering))
		for i, item := range q.steering {
			steering[i] = item.text
		}
		q.steering = nil
	}
	if len(q.followUp) > 0 {
		followUp = make([]string, len(q.followUp))
		for i, item := range q.followUp {
			followUp[i] = item.text
		}
		q.followUp = nil
	}
	return steering, followUp
}

// Steer queues a mid-turn course-correction message delivered inside the active
// inner loop before the next model step (or before an idle turn concludes).
func (s *Session) Steer(text string) error {
	return s.SteerWithBlocks(text, nil)
}

// SteerWithBlocks queues a mid-turn course-correction message with optional extra blocks
// (such as BlockImage) delivered inside the active inner loop.
func (s *Session) SteerWithBlocks(text string, extraBlocks []model.Block) error {
	return s.queue.enqueueSteeringBlocks(text, extraBlocks)
}

// FollowUp queues a follow-up prompt executed only after the active inner loop
// settles with no remaining tool calls or steering messages.
func (s *Session) FollowUp(text string) error {
	return s.FollowUpWithBlocks(text, nil)
}

// FollowUpWithBlocks queues a follow-up prompt with optional extra blocks (such as BlockImage)
// executed only after the active inner loop settles.
func (s *Session) FollowUpWithBlocks(text string, extraBlocks []model.Block) error {
	return s.queue.enqueueFollowUpBlocks(text, extraBlocks)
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
