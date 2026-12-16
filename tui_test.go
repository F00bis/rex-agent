package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/charmbracelet/x/ansi"
)

func TestChatTUITurnHistoryAndFailure(t *testing.T) {
	first := agentTestTextDelta("Let me check.")
	first.ToolCalls = []components.ChatStreamToolCall{agentTestCallDelta(0, "call", "lookup", "{}")}
	agent, client := newAgentTestClient(t,
		agentTestStream(t, thinkingChunk(0, "Checking "), thinkingChunk(0, "files."), thinkingChunk(1, "Reviewing paths."), agentTestChunk(first)),
		agentTestStream(t, agentTestChunk(agentTestTextDelta("Found it."))),
		agentTestStream(t, agentTestChunk(agentTestTextDelta("**Partial reply")),
			components.ChatStreamChunk{Error: &components.ChatStreamChunkError{Code: 503, Message: "provider unavailable"}}),
		agentTestStream(t, agentTestChunk(agentTestTextDelta("Back online."))),
	)
	agent.AddTools([]Tool{agentTestTool("lookup", func(context.Context, json.RawMessage) (string, error) {
		return "lookup result", nil
	})})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	m := newChatTUI(ctx, agent.model, agent.runTurn, nil)
	defer m.close()
	m.Init()
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 25})
	m.input.SetValue("   ")
	if _, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter}); cmd != nil || len(m.entries) != 0 {
		t.Fatal("whitespace-only prompt started a turn")
	}
	finishTurn := func(prompt string) {
		t.Helper()
		m.input.SetValue(prompt)
		m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		if m.events == nil || !m.spinning || m.entries[m.thinking-1].text != prompt {
			t.Fatal("submission did not immediately show the prompt and pending state")
		}
		m.input.SetValue("Draft next message")
		if _, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter}); cmd != nil {
			t.Fatal("second submit started while a turn was active")
		}
		for m.events != nil {
			msg := readTurnEvents(ctx, m.events)()
			if msg == nil {
				t.Fatal("turn stream closed before completion")
			}
			m.Update(msg)
		}
		drainReveals(t, m)
		if m.spinning || m.events != nil {
			t.Fatal("completed turn left the composer busy")
		}
		if m.input.Value() != "Draft next message" {
			t.Fatal("streaming discarded the next prompt's draft")
		}
	}

	finishTurn("Find it")
	if got := entryTexts(m); !slices.Equal(got, []string{"Find it", "Checking files.", "Reviewing paths.", "Let me check.", "Running tool… (1/1)", "Reviewing tool results…", "Found it."}) {
		t.Fatalf("tool rounds did not produce separate replies: %+v", m.entries)
	}
	committed := []components.ChatMessages{
		agentTestUser("Find it"), client.requests[1].Messages[1],
		agentTestToolResult("call", "lookup result"), components.CreateChatMessagesAssistant(agentTestAssistant("Found it.")),
	}
	assertAgentJSON(t, m.history, committed)

	finishTurn("Fail this turn")
	last := len(m.entries) - 1
	if m.entries[last-1].text != "**Partial reply" || m.entries[last-1].markdown || m.entries[last].role != "Turn failed" || !strings.Contains(m.entries[last].text, "provider unavailable") {
		t.Fatalf("failed turn did not retain its partial reply and error: %+v", m.entries)
	}
	assertAgentJSON(t, m.history, committed)

	finishTurn("Try again")
	assertAgentJSON(t, client.requests[3].Messages, append(committed, agentTestUser("Try again")))
}

func thinkingChunk(index int64, text string) components.ChatStreamChunk {
	return agentTestChunk(components.ChatStreamDelta{ReasoningDetails: []components.ReasoningDetailUnion{
		components.CreateReasoningDetailUnionReasoningSummary(components.ReasoningDetailSummary{Index: &index, Summary: text}),
	}})
}

func entryTexts(m *chatTUI) []string {
	var texts []string
	for _, entry := range m.entries {
		texts = append(texts, entry.text)
	}
	return texts
}

func drainReveals(t *testing.T, m *chatTUI) {
	t.Helper()
	for i := 0; m.revealScheduled; i++ {
		if i >= 1000 {
			t.Fatal("presentation did not drain")
		}
		m.Update(revealTickMsg{})
	}
}

func TestChatTUIThinkingRowsAndPacedReply(t *testing.T) {
	m := newChatTUI(t.Context(), "model", nil, nil)
	defer m.close()
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 20})
	m.beginRound("Waiting for model…")
	m.Update(turnEvents{
		{summary: &thinkingSummary{text: "Checking "}},
		{summary: &thinkingSummary{text: "files."}},
		{summary: &thinkingSummary{text: "Reviewing paths.", key: summaryKey{id: "second"}}},
		{delta: []byte("👩‍💻e\u0301 This is the entire reply in one provider chunk.")},
		{result: &turnResult{err: errors.New("network error")}},
	})
	assertSpinner := func(text string) {
		t.Helper()
		want := ansi.Strip(m.spinner.View()) + " " + text
		if !m.spinning || !strings.Contains(ansi.Strip(m.chat.View()), want) {
			t.Fatalf("no inline spinner for %q: %q", text, m.chat.View())
		}
	}
	assertSpinner("Checking files.")
	m.Update(revealTickMsg{})
	assertSpinner("Reviewing paths.")
	m.input.SetValue("Next question")
	if _, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter}); cmd != nil {
		t.Fatal("submission accepted while the previous reply was still buffered")
	}
	m.Update(revealTickMsg{})
	if m.spinning || len(m.entries) != 3 || m.entries[2].text != "👩‍💻e\u0301" {
		t.Fatalf("first tick should reveal exactly two graphemes and stop the spinner: %+v", m.entries)
	}
	m.Update(revealTickMsg{})
	if m.entries[2].text != "👩‍💻e\u0301 T" {
		t.Fatalf("second tick revealed %q", m.entries[2].text)
	}
	drainReveals(t, m)
	if got := entryTexts(m); !slices.Equal(got, []string{"Checking files.", "Reviewing paths.", "👩‍💻e\u0301 This is the entire reply in one provider chunk.", "network error"}) {
		t.Fatalf("unexpected transcript after draining: %q", got)
	}
}

func TestChatTUIToolProgressWithoutSummaries(t *testing.T) {
	first := agentTestTextDelta("Checking now.")
	first.ToolCalls = []components.ChatStreamToolCall{
		agentTestCallDelta(0, "read-call", "read", `{"path":"agent.go","start_line":42}`),
		agentTestCallDelta(1, "grep-call", "grep", `{"pattern":"RunTurn","path":"src"}`),
	}
	agent, _ := newAgentTestClient(t,
		agentTestStream(t, agentTestChunk(first)),
		agentTestStream(t, agentTestChunk(agentTestTextDelta("Done."))),
	)
	agent.AddTools([]Tool{
		agentTestTool("read", func(context.Context, json.RawMessage) (string, error) { return "file contents", nil }),
		agentTestTool("grep", func(context.Context, json.RawMessage) (string, error) { return "", errors.New("search unavailable") }),
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	m := newChatTUI(ctx, agent.model, agent.runTurn, nil)
	defer m.close()
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 25})
	m.input.SetValue("Check the code")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	assertActive := func(text string) {
		t.Helper()
		want := ansi.Strip(m.spinner.View()) + " " + text
		if !m.spinning || m.thinking < 0 || !strings.Contains(ansi.Strip(m.chat.View()), want) {
			t.Fatalf("no inline spinner for %q: %q", text, m.chat.View())
		}
	}
	assertActive("Waiting for model…")
	for m.events != nil {
		msg := readTurnEvents(ctx, m.events)()
		if msg == nil {
			t.Fatal("turn stream closed before completion")
		}
		m.Update(msg)
	}
	m.Update(revealTickMsg{})
	if got := entryTexts(m); !slices.Equal(got, []string{"Check the code", "Waiting for model…", "Ch"}) {
		t.Fatalf("tool status overtook paced text: %q", got)
	}
	for range 6 {
		m.Update(revealTickMsg{})
	}
	const read = `Reading file "agent.go":42… (1/2)`
	const grep = `Searching file contents "RunTurn" in "src"… (2/2)`
	assertActive(read)
	m.Update(revealTickMsg{})
	assertActive(grep)
	m.Update(revealTickMsg{})
	assertActive("Reviewing tool results…")
	drainReveals(t, m)
	want := []string{"Check the code", "Waiting for model…", "Checking now.", read, grep,
		"Search failed: tool returned an error (2/2)", "Reviewing tool results…", "Done."}
	if got := entryTexts(m); !slices.Equal(got, want) || m.spinning {
		t.Fatalf("unexpected completed transcript or spinner: %q", got)
	}
}

func TestChatTUIScrollDuringStream(t *testing.T) {
	m := newChatTUI(t.Context(), "model", nil, nil)
	defer m.close()
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 10})
	m.assistant = -1
	m.Update(turnEvents{{delta: []byte(strings.Repeat("older line\n", 25))}})
	drainReveals(t, m)
	if !m.chat.AtBottom() || m.chat.AtTop() {
		t.Fatal("new output did not scroll the viewport to the bottom")
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
	oldOffset := m.chat.YOffset()
	m.Update(turnEvents{{delta: []byte(strings.Repeat("new line\n", 4))}})
	drainReveals(t, m)
	if m.chat.AtBottom() || m.chat.YOffset() != oldOffset {
		t.Fatal("streaming pulled the viewport away from the older lines")
	}
	for i := 0; i < 10 && !m.chat.AtBottom(); i++ {
		m.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	}
	if !m.chat.AtBottom() {
		t.Fatal("could not page back to the bottom")
	}
	m.Update(turnEvents{{delta: []byte("latest line\n")}})
	drainReveals(t, m)
	if !m.chat.AtBottom() || !strings.Contains(ansi.Strip(m.View().Content), "latest line") {
		t.Fatal("viewport did not resume following the stream")
	}
}

func TestChatTUIRendersOnlyCompletedFinalReplyAsMarkdown(t *testing.T) {
	const preamble = "**Checking**"
	const reply = "# Result\n\n- **First item**\n\n```go\nfmt.Println(42)\n```"
	m := newChatTUI(t.Context(), "model", nil, nil)
	defer m.close()
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 20})
	m.Update(turnEvents{
		{delta: []byte(preamble)},
		{newRound: true},
		{delta: []byte(reply)},
	})
	drainReveals(t, m)
	before := ansi.Strip(m.chat.GetContent())
	if !strings.Contains(before, "# Result") || !strings.Contains(before, "**First item**") || !strings.Contains(before, "```go") {
		t.Fatalf("unfinished reply did not display raw Markdown: %q", before)
	}
	history := []components.ChatMessages{components.CreateChatMessagesAssistant(agentTestAssistant(reply))}
	m.Update(turnEvents{{result: &turnResult{history: history}}})
	after := ansi.Strip(m.chat.GetContent())
	for _, want := range []string{preamble, "Result", "• First item", "fmt.Println(42)"} {
		if !strings.Contains(after, want) {
			t.Errorf("completed transcript is missing %q: %q", want, after)
		}
	}
	for _, marker := range []string{"# Result", "**First item**", "```"} {
		if strings.Contains(after, marker) {
			t.Errorf("completed reply still contains %q: %q", marker, after)
		}
	}
	if m.entries[m.assistant].text != reply {
		t.Error("rendering changed the source reply")
	}
	assertAgentJSON(t, m.history, history)
}

func TestChatTUIMarkdownReflowsWithoutFollowingWhenScrolledUp(t *testing.T) {
	m := newChatTUI(t.Context(), "model", nil, nil)
	defer m.close()
	m.Update(tea.WindowSizeMsg{Width: 88, Height: 12})
	m.entries = []chatEntry{{role: "You", text: strings.Repeat("Older message\n", 20)}}
	m.updateTranscript(true)
	m.Update(turnEvents{{delta: []byte("# Result\n\n" + strings.Repeat("A paragraph with enough words to reflow. ", 6))}})
	drainReveals(t, m)
	m.chat.GotoTop()
	m.chat.SetYOffset(3)
	m.Update(turnEvents{{result: &turnResult{}}})
	if m.chat.YOffset() != 3 {
		t.Fatal("Markdown completion moved the viewport")
	}
	wide := ansi.Strip(m.entries[m.assistant].rendered)
	m.Update(tea.WindowSizeMsg{Width: 30, Height: 12})
	narrow := ansi.Strip(m.entries[m.assistant].rendered)
	if m.chat.YOffset() != 3 {
		t.Fatal("Markdown reflow moved the viewport to the bottom")
	}
	if lipgloss.Height(narrow) <= lipgloss.Height(wide) || lipgloss.Width(narrow) > m.chat.Width() {
		t.Fatalf("Markdown did not reflow to %d columns: %q", m.chat.Width(), narrow)
	}
}

func TestChatTUILayoutResizes(t *testing.T) {
	const model = "deepseek/deepseek-v4.1-flash-1017"
	m := newChatTUI(t.Context(), model, nil, nil)
	defer m.close()
	m.Init()
	m.entries = []chatEntry{{role: "Rex", text: strings.Repeat("世界🙂", 30)}}
	for _, size := range []tea.WindowSizeMsg{{Width: 100, Height: 12}, {Width: 42, Height: 8}, {Width: 20, Height: 6}, {Width: 4, Height: 3}, {Width: 1, Height: 1}} {
		m.Update(size)
		content := m.View().Content
		if lipgloss.Width(content) > size.Width || lipgloss.Height(content) != size.Height {
			t.Errorf("view is %dx%d in a %dx%d window", lipgloss.Width(content), lipgloss.Height(content), size.Width, size.Height)
		}
		plain := ansi.Strip(content)
		if size.Width >= sidebarBreakpoint && !strings.Contains(plain, "Session") {
			t.Error("wide view is missing the sidebar")
		}
		if size.Width == 42 && (strings.Contains(plain, "Session") || !strings.Contains(plain, model)) {
			t.Error("narrow view did not move the model into the header")
		}
	}
}

func TestChatTUIQuitCancelsBlockedStream(t *testing.T) {
	full := make(chan struct{})
	stopped := make(chan struct{})
	run := func(ctx context.Context, _ []components.ChatMessages, emit func(turnEvent)) ([]components.ChatMessages, error) {
		defer close(stopped)
		for range turnBufferSize {
			emit(turnEvent{kind: turnText, text: "queued"})
		}
		close(full)
		emit(turnEvent{kind: turnText, text: "blocked until the turn is canceled"})
		return nil, ctx.Err()
	}
	m := newChatTUI(t.Context(), "model", run, nil)
	defer m.close()
	m.input.SetValue("Start")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	select {
	case <-full:
	case <-time.After(5 * time.Second):
		t.Fatal("turn did not fill the event buffer")
	}
	_, quit := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if quit == nil {
		t.Fatal("Ctrl+C did not request quit")
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Ctrl+C left the worker blocked writing to the event buffer")
	}
}
