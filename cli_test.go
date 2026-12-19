package main

import (
	"context"
	"errors"
	"log"
	"slices"
	"strings"
	"testing"
)

type scriptedSession func(text string) []turnEvent

func (s scriptedSession) Submit(_ context.Context, text string) (<-chan turnEvent, error) {
	script := s(text)
	events := make(chan turnEvent, len(script)+1)
	events <- turnEvent{kind: turnUserMessage, text: text}
	for _, event := range script {
		events <- event
	}
	close(events)
	return events, nil
}

// Both frontends render this script without starting a provider or tool runner.
func toolTurnScript() []turnEvent {
	return []turnEvent{
		{kind: turnModelWait},
		{kind: turnText, text: "Checking now."},
		{kind: turnToolStarted, tool: "read", detail: `"agent.go":42`, position: 1, total: 2},
		{kind: turnToolStarted, tool: "grep", detail: `"RunTurn" in "src"`, position: 2, total: 2},
		{kind: turnToolFailed, tool: "grep", position: 2, total: 2, reason: "tool returned an error"},
		{kind: turnToolHandoff},
		{kind: turnText, text: "Done."},
		{kind: turnCompleted},
	}
}

func TestChatCLIWithScriptedSession(t *testing.T) {
	var submitted []string
	session := scriptedSession(func(text string) []turnEvent {
		submitted = append(submitted, text)
		if text == "" {
			return []turnEvent{{kind: turnCompleted}}
		}
		return toolTurnScript()
	})
	var out, logs strings.Builder
	err := runChatCLI(t.Context(), session, strings.NewReader("Check the code\n\n"), &out, cliOptions{
		model: "test-model", logger: log.New(&logs, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(submitted, []string{"Check the code", ""}) {
		t.Errorf("submitted = %q", submitted)
	}
	want := "Chatting with test-model\nYou:\nrex: Waiting for model…\nrex: Checking now.\n" +
		"rex: Reading file \"agent.go\":42… (1/2)\nrex: Searching file contents \"RunTurn\" in \"src\"… (2/2)\n" +
		"rex: Search failed: tool returned an error (2/2)\nrex: Done.\nYou:\nYou:\n"
	if out.String() != want {
		t.Errorf("output = %q, want %q", out.String(), want)
	}
	if !strings.Contains(logs.String(), "Ending chat session") {
		t.Errorf("missing EOF log: %q", logs.String())
	}
}

func TestChatCLIDrainsOutputBeforeReturningTurnFailure(t *testing.T) {
	wantErr := errors.New("provider failed")
	session := scriptedSession(func(text string) []turnEvent {
		if text != "Hi" {
			t.Fatalf("submitted another turn after failure: %q", text)
		}
		return []turnEvent{{kind: turnText, text: "部分🙂"}, {kind: turnFailed, err: wantErr}}
	})
	var out strings.Builder
	err := runChatCLI(t.Context(), session, strings.NewReader("Hi\nDo not send\n"), &out, cliOptions{model: "test-model"})
	if !errors.Is(err, wantErr) || out.String() != "Chatting with test-model\nYou:\nrex: 部分🙂\n" {
		t.Fatalf("output = %q, error = %v", out.String(), err)
	}
}
