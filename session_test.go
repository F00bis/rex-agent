package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/OpenRouterTeam/go-sdk/models/components"
)

func TestChatSessionPreservesHistoryAcrossTurns(t *testing.T) {
	first := agentTestTextDelta("I’ll check the files.")
	const args = `{"pattern":"RunTurn","path":"."}`
	first.ToolCalls = []components.ChatStreamToolCall{agentTestCallDelta(0, "search", "grep", args)}
	agent, client := newAgentTestClient(t,
		agentTestStream(t, agentTestChunk(first)),
		agentTestStream(t, agentTestChunk(agentTestTextDelta("Found it."))),
		agentTestStream(t, agentTestChunk(agentTestTextDelta("Partial reply")),
			components.ChatStreamChunk{Error: &components.ChatStreamChunkError{Code: 503, Message: "provider unavailable"}}),
		agentTestStream(t, agentTestChunk(agentTestTextDelta("Back online."))),
	)
	agent.AddTools([]Tool{agentTestTool("grep", func(context.Context, json.RawMessage) (string, error) {
		return "files found", nil
	})})
	session := newChatSession(agent.runTurn)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	turn := func(text string, want ...turnEventKind) []turnEvent {
		t.Helper()
		stream, err := session.Submit(ctx, text)
		if err != nil {
			t.Fatal(err)
		}
		var events []turnEvent
		var kinds []turnEventKind
		for event := range stream {
			events = append(events, event)
			kinds = append(kinds, event.kind)
		}
		if !slices.Equal(kinds, want) || events[0].text != text {
			t.Fatalf("events = %+v, want kinds %v and user text %q", events, want, text)
		}
		return events
	}
	turn("Find files", turnUserMessage, turnModelWait, turnText, turnToolStarted, turnToolHandoff, turnText, turnCompleted)
	failed := turn("Fail this turn", turnUserMessage, turnModelWait, turnText, turnFailed)
	if failed[2].text != "Partial reply" || failed[3].err == nil {
		t.Fatalf("failed turn missing partial output or error: %+v", failed)
	}
	turn("Try again", turnUserMessage, turnModelWait, turnText, turnCompleted)
	assistant := agentTestAssistant("I’ll check the files.")
	assistant.ToolCalls = []components.ChatToolCall{agentTestCall("search", "grep", args)}
	committed := []components.ChatMessages{
		agentTestUser("Find files"), components.CreateChatMessagesAssistant(assistant),
		agentTestToolResult("search", "files found"), components.CreateChatMessagesAssistant(agentTestAssistant("Found it.")),
	}
	assertAgentJSON(t, client.requests[1].Messages, committed[:3])
	assertAgentJSON(t, client.requests[2].Messages, append(slices.Clone(committed), agentTestUser("Fail this turn")))
	assertAgentJSON(t, client.requests[3].Messages, append(slices.Clone(committed), agentTestUser("Try again")))
}

func TestChatSessionRejectsOverlapAndCancelsFullStream(t *testing.T) {
	full, stopped := make(chan struct{}), make(chan struct{})
	var requests [][]components.ChatMessages
	session := newChatSession(func(ctx context.Context, history []components.ChatMessages, emit func(turnEvent)) ([]components.ChatMessages, error) {
		requests = append(requests, history)
		if len(requests) == 1 {
			defer close(stopped)
			for range turnBufferSize - 1 { // The user event occupies one slot.
				emit(turnEvent{kind: turnText, text: "queued"})
			}
			close(full)
			emit(turnEvent{kind: turnText, text: "blocked"})
		}
		// Even a runner returning success after cancellation must not commit.
		return history, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	turnCtx, cancelTurn := context.WithCancel(ctx)
	defer cancelTurn()
	stream, err := session.Submit(turnCtx, "Canceled")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-full:
	case <-ctx.Done():
		t.Fatal("turn did not fill the buffer")
	}
	if _, err := session.Submit(ctx, "Overlapping"); !errors.Is(err, errTurnActive) {
		t.Fatalf("overlapping submission error = %v", err)
	}
	cancelTurn()
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("runner stayed blocked with no reader after cancellation")
	}
	for range stream {
	}
	if _, err := session.Submit(turnCtx, "Already canceled"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled submission error = %v", err)
	}
	next, err := session.Submit(ctx, "Retry")
	if err != nil {
		t.Fatal(err)
	}
	for range next {
	}
	assertAgentJSON(t, requests[1], []components.ChatMessages{agentTestUser("Retry")})
}
