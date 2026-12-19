package main

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

const turnBufferSize = 64

var errTurnActive = errors.New("a chat turn is already active")

// chatSession is the frontend boundary. An accepted submission emits the user
// message, runner events, and the outcome in order, then closes the stream.
// Callers must drain the stream or cancel ctx. Cancellation can omit the
// outcome if the consumer has stopped reading. Closure means the turn is idle.
type chatSession interface {
	Submit(ctx context.Context, text string) (<-chan turnEvent, error)
}

type turnEventKind uint8

const (
	turnText turnEventKind = iota
	turnModelWait
	turnToolStarted
	turnToolFailed
	turnToolHandoff
	turnSummary
	turnUserMessage
	turnCompleted
	turnFailed
)

type turnEvent struct {
	kind     turnEventKind
	text     string
	tool     string
	detail   string
	position int
	total    int
	reason   string
	summary  thinkingSummary
	err      error
}

type thinkingSummary struct {
	text string
	key  summaryKey
}

type summaryKey struct {
	id       string
	index    int64
	hasIndex bool
}

type turnRunner func(context.Context, []components.ChatMessages, func(turnEvent)) ([]components.ChatMessages, error)

type agentSession struct {
	run turnRunner

	mu      sync.Mutex
	active  bool
	history []components.ChatMessages
}

func newChatSession(run turnRunner) *agentSession {
	return &agentSession{run: run}
}

func userChatMessage(text string) components.ChatMessages {
	return components.CreateChatMessagesUser(components.ChatUserMessage{
		Content: components.CreateChatUserMessageContentStr(text),
		Role:    components.ChatUserMessageRoleUser,
	})
}

func (s *agentSession) Submit(ctx context.Context, text string) (<-chan turnEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.active {
		return nil, errTurnActive
	}
	s.active = true
	history := append(slices.Clone(s.history), userChatMessage(text))
	events := make(chan turnEvent, turnBufferSize)
	go s.runSubmission(ctx, text, history, events)
	return events, nil
}

func (s *agentSession) runSubmission(ctx context.Context, text string, history []components.ChatMessages, events chan<- turnEvent) {
	defer func() {
		s.mu.Lock()
		s.active = false
		close(events)
		s.mu.Unlock()
	}()
	send := func(event turnEvent) bool {
		if ctx.Err() != nil {
			return false
		}
		select {
		case events <- event:
			return true
		case <-ctx.Done():
			return false
		}
	}
	if !send(turnEvent{kind: turnUserMessage, text: text}) {
		return
	}
	next, err := s.run(ctx, history, func(event turnEvent) { send(event) })
	if err != nil {
		send(turnEvent{kind: turnFailed, err: err})
		return
	}
	s.mu.Lock()
	if ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.history = next
	s.mu.Unlock()
	send(turnEvent{kind: turnCompleted})
}
