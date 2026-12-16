package main

import (
	"context"
	"log"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/OpenRouterTeam/go-sdk/models/components"
	"github.com/charmbracelet/x/ansi"
)

const (
	sidebarBreakpoint = 76
	turnBufferSize    = 64
	revealInterval    = 16 * time.Millisecond
	progressInterval  = 100 * time.Millisecond
	charsPerTick      = 2
)

var (
	titleStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("39"))
	userStyle  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#00B8D4"))
	rexStyle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#E61919"))
	mutedStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	errorStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("203"))
)

type chatEntry struct {
	role        string
	text        string
	markdown    bool
	rendered    string
	renderWidth int
}

type turnRunner func(context.Context, []components.ChatMessages, func(turnEvent)) ([]components.ChatMessages, error)

type turnResult struct {
	history []components.ChatMessages
	err     error
}

type tuiTurnEvent struct {
	delta    []byte
	summary  *thinkingSummary
	progress *turnEvent
	newRound bool
	result   *turnResult
}

type turnEvents []tuiTurnEvent
type revealTickMsg struct{}

type chatTUI struct {
	ctx    context.Context
	cancel context.CancelFunc
	worker sync.WaitGroup
	run    turnRunner
	logger *log.Logger
	model  string

	input   textinput.Model
	chat    viewport.Model
	spinner spinner.Model
	width   int
	height  int
	sidebar int
	inset   int
	header  string

	history         []components.ChatMessages
	entries         []chatEntry
	events          <-chan tuiTurnEvent
	pending         []tuiTurnEvent // presentation queue, in provider order
	assistant       int            // active reply row, or -1 before its first text
	thinking        int            // active thinking row, or -1 when stopped
	summaries       map[summaryKey]int
	spinning        bool
	revealScheduled bool
	holdProgress    bool
	receivedText    bool
}

func runChatTUI(ctx context.Context, agent *Agent, logger *log.Logger) error {
	m := newChatTUI(ctx, agent.model, agent.runTurn, logger)
	defer m.close()
	_, err := tea.NewProgram(m, tea.WithContext(ctx)).Run()
	return err
}

func newChatTUI(ctx context.Context, model string, run turnRunner, logger *log.Logger) *chatTUI {
	ctx, cancel := context.WithCancel(ctx)
	input := textinput.New()
	input.Placeholder = "Type a message…"
	return &chatTUI{
		ctx: ctx, cancel: cancel, run: run, logger: logger, model: terminalText(model),
		input: input, chat: viewport.New(viewport.WithWidth(1), viewport.WithHeight(0)),
		assistant: -1, thinking: -1,
	}
}

func (m *chatTUI) close() {
	m.cancel()
	m.worker.Wait()
}

func (m *chatTUI) Init() tea.Cmd { return m.input.Focus() }

func (m *chatTUI) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.resize(msg.Width, msg.Height)
		return m, nil
	case tea.KeyPressMsg:
		switch msg.String() {
		case "ctrl+c":
			m.cancel()
			return m, tea.Quit
		case "enter":
			return m, m.submit()
		case "pgup":
			m.chat.PageUp()
			return m, nil
		case "pgdown":
			m.chat.PageDown()
			return m, nil
		}
	case tea.MouseWheelMsg:
		if msg.Y >= lipgloss.Height(m.header) && msg.Y < lipgloss.Height(m.header)+m.chat.Height() && msg.X < m.width-m.sidebar {
			m.chat, _ = m.chat.Update(msg)
		}
		return m, nil
	case spinner.TickMsg:
		if !m.spinning {
			return m, nil
		}
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		if cmd != nil {
			m.updateTranscript(m.chat.AtBottom())
		}
		return m, cmd
	case turnEvents:
		return m, m.applyEvents(msg)
	case revealTickMsg:
		m.revealScheduled = false
		m.holdProgress = false
		return m, m.advanceTranscript(charsPerTick)
	}

	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

func (m *chatTUI) submit() tea.Cmd {
	text := m.input.Value()
	if m.events != nil || len(m.pending) != 0 || strings.TrimSpace(text) == "" {
		return nil
	}
	follow := m.chat.AtBottom()
	m.input.Reset()
	m.entries = append(m.entries, chatEntry{role: "You", text: text})
	m.receivedText = false
	m.beginRound(turnEvent{kind: turnModelWait}.status())
	spin := m.syncSpinner()
	m.updateTranscript(follow)

	history := append(slices.Clone(m.history), userChatMessage(text))
	events := make(chan tuiTurnEvent, turnBufferSize)
	m.events = events
	m.worker.Add(1)
	go func() {
		defer m.worker.Done()
		defer close(events)
		send := func(event tuiTurnEvent) {
			select {
			case events <- event:
			case <-m.ctx.Done():
			}
		}
		if m.logger != nil {
			m.logger.Println("Starting turn")
		}
		next, err := m.run(m.ctx, history, func(event turnEvent) {
			switch event.kind {
			case turnText:
				if event.text != "" {
					send(tuiTurnEvent{delta: []byte(event.text)})
				}
			case turnToolHandoff:
				send(tuiTurnEvent{newRound: true})
			case turnSummary:
				send(tuiTurnEvent{summary: &event.summary})
			case turnToolStarted, turnToolFailed:
				send(tuiTurnEvent{progress: &event})
				// The initial model wait is already visible on submission.
			}
		})
		if m.logger != nil {
			if err != nil {
				m.logger.Printf("Turn ended: %v", err)
			} else {
				m.logger.Println("Turn completed")
			}
		}
		send(tuiTurnEvent{result: &turnResult{history: next, err: err}})
	}()

	return tea.Batch(readTurnEvents(m.ctx, events), spin)
}

// A single command reads this channel at a time. Drain available events together
// to avoid rewrapping the whole transcript for every small streaming fragment.
func readTurnEvents(ctx context.Context, events <-chan tuiTurnEvent) tea.Cmd {
	return func() tea.Msg {
		select {
		case <-ctx.Done():
			return nil
		case event, ok := <-events:
			if !ok {
				return nil
			}
			batch := turnEvents{event}
			for len(batch) < turnBufferSize && event.result == nil {
				select {
				case event, ok = <-events:
					if !ok {
						return batch
					}
					batch = append(batch, event)
				default:
					return batch
				}
			}
			return batch
		}
	}
}

func (m *chatTUI) applyEvents(events turnEvents) tea.Cmd {
	for _, event := range events {
		if event.result != nil {
			m.events = nil
		}
		// Join neighboring fragments before measuring graphemes; a provider
		// can split an emoji or combining sequence across stream events.
		if n := len(m.pending); n > 0 && len(event.delta) > 0 && len(m.pending[n-1].delta) > 0 {
			m.pending[n-1].delta = append(m.pending[n-1].delta, event.delta...)
		} else {
			m.pending = append(m.pending, event)
		}
	}
	paint := m.advanceTranscript(0)
	if m.events != nil {
		return tea.Batch(paint, readTurnEvents(m.ctx, m.events))
	}
	return paint
}

func (m *chatTUI) beginRound(status string) {
	m.assistant = -1
	m.thinking = len(m.entries)
	m.summaries = make(map[summaryKey]int)
	m.entries = append(m.entries, chatEntry{role: "Thinking", text: status})
}

func (m *chatTUI) addSummary(summary *thinkingSummary) {
	idx, exists := m.summaries[summary.key]
	if !exists {
		if m.thinking >= 0 && len(m.summaries) == 0 {
			idx = m.thinking // replace the round's fallback label in place
			m.entries[idx].text = ""
		} else {
			idx = len(m.entries)
			m.entries = append(m.entries, chatEntry{role: "Thinking"})
		}
		m.summaries[summary.key] = idx
		m.thinking = idx
		m.assistant = -1
		m.holdProgress = true
	}
	m.entries[idx].text += summary.text
	m.entries[idx].rendered = ""
}

func (m *chatTUI) syncSpinner() tea.Cmd {
	if m.thinking < 0 {
		m.spinning = false
	} else if !m.spinning {
		m.spinning = true
		m.spinner = spinner.New(spinner.WithSpinner(spinner.Dot), spinner.WithStyle(rexStyle))
		return m.spinner.Tick
	}
	return nil
}

// Non-text events can be shown immediately, but never overtake queued text.
// Only reveal ticks have a character budget.
func (m *chatTUI) advanceTranscript(budget int) tea.Cmd {
	follow := m.chat.AtBottom()
	changed := false
	for len(m.pending) > 0 {
		event := &m.pending[0]
		if m.holdProgress {
			// Even when many events arrive in one batch, give each new
			// progress row a visible spinner frame before moving on.
			if event.summary == nil {
				break
			}
			if _, exists := m.summaries[event.summary.key]; !exists {
				break
			}
		}
		if len(event.delta) > 0 {
			if budget == 0 {
				break
			}
			n := 0
			for budget > 0 && n < len(event.delta) {
				cluster, _ := ansi.FirstGraphemeCluster(event.delta[n:], ansi.GraphemeWidth)
				n += len(cluster)
				budget--
			}
			if m.assistant < 0 {
				m.assistant = len(m.entries)
				m.entries = append(m.entries, chatEntry{role: "Rex"})
			}
			entry := &m.entries[m.assistant]
			entry.text += string(event.delta[:n])
			entry.rendered = ""
			m.thinking, m.receivedText, changed = -1, true, true
			event.delta = event.delta[n:]
			if len(event.delta) > 0 {
				break
			}
		}
		switch {
		case event.result != nil:
			m.thinking, changed = -1, true
			if event.result.err != nil {
				m.entries = append(m.entries, chatEntry{role: "Turn failed", text: event.result.err.Error()})
			} else {
				m.history = event.result.history
				if m.assistant >= 0 {
					entry := &m.entries[m.assistant]
					entry.markdown = true
					entry.rendered = ""
				}
				if !m.receivedText {
					m.entries = append(m.entries, chatEntry{role: "Session", text: "No text returned."})
				}
			}
		case event.newRound:
			m.beginRound(turnEvent{kind: turnToolHandoff}.status())
			m.holdProgress = true
			budget = 0
			changed = true
		case event.progress != nil:
			role := "Thinking"
			m.thinking = len(m.entries)
			failed := event.progress.kind == turnToolFailed
			if failed {
				role, m.thinking = "Tool failed", -1
			}
			m.entries = append(m.entries, chatEntry{role: role, text: event.progress.status()})
			m.assistant = -1
			m.holdProgress = !failed
			changed = true
		case event.summary != nil:
			m.addSummary(event.summary)
			changed = true
		}
		*event = tuiTurnEvent{}
		m.pending = m.pending[1:]
	}
	spin := m.syncSpinner()
	if changed {
		m.updateTranscript(follow)
	}
	if (len(m.pending) > 0 || m.holdProgress) && !m.revealScheduled {
		m.revealScheduled = true
		delay := revealInterval
		if m.holdProgress {
			delay = progressInterval
		}
		return tea.Batch(spin, tea.Tick(delay, func(time.Time) tea.Msg { return revealTickMsg{} }))
	}
	return spin
}

func (m *chatTUI) resize(width, height int) {
	follow := m.chat.AtBottom()
	m.width, m.height = max(1, width), max(1, height)
	m.sidebar, m.inset = 0, 0
	if m.width >= sidebarBreakpoint && m.height >= 8 {
		m.sidebar = min(32, m.width/3)
	}
	if m.width >= 8 {
		m.inset = 1
	}
	m.header = m.renderHeader()
	chatWidth := m.width - m.sidebar - 2*m.inset
	chatHeight := m.height - 1 // composer
	if m.header != "" {
		chatHeight -= lipgloss.Height(m.header)
	}
	if m.height >= 4 {
		chatHeight-- // footer
	}
	m.chat.SetWidth(chatWidth)
	m.chat.SetHeight(chatHeight)
	m.input.SetWidth(max(1, chatWidth-lipgloss.Width(m.input.Prompt)-1))
	m.updateTranscript(follow)
}

func (m *chatTUI) updateTranscript(follow bool) {
	var transcript strings.Builder
	for i := range m.entries {
		if i > 0 {
			transcript.WriteString("\n\n")
		}
		entry := &m.entries[i]
		if entry.rendered == "" || entry.renderWidth != m.chat.Width() {
			entry.renderWidth = m.chat.Width()
			entry.rendered = entry.render()
		}
		if entry.role == "Thinking" || entry.role == "Tool failed" {
			if i == m.thinking {
				transcript.WriteString(m.spinner.View())
			} else if entry.role == "Tool failed" {
				transcript.WriteString(errorStyle.Render("!"))
			} else {
				transcript.WriteString(mutedStyle.Render("·"))
			}
			transcript.WriteByte(' ')
		}
		transcript.WriteString(entry.rendered)
	}
	if len(m.entries) == 0 {
		transcript.WriteString(mutedStyle.Render("Start a conversation with Rex."))
	}
	m.chat.SetContent(transcript.String())
	if follow {
		m.chat.GotoBottom()
	}
}

func (entry *chatEntry) render() string {
	text := terminalText(entry.text)
	style := mutedStyle
	switch entry.role {
	case "Thinking":
		return style.Render(ansi.Wrap(text, max(1, entry.renderWidth-2), ""))
	case "Tool failed":
		return errorStyle.Render(ansi.Wrap(text, max(1, entry.renderWidth-2), ""))
	case "You":
		style = userStyle
	case "Rex":
		style = rexStyle
		if entry.markdown {
			return style.Render(entry.role) + "\n" + renderReplyMarkdown(text, entry.renderWidth)
		}
	case "Turn failed":
		style = errorStyle
	}
	return style.Render(entry.role) + "\n" + ansi.Wrap(text, entry.renderWidth, "")
}

func (m *chatTUI) renderHeader() string {
	if m.height < 2 {
		return ""
	}
	const title = "Rex Agent"
	width := m.width - 2*m.inset
	header := titleStyle.Render(ansi.Truncate(title, width, ""))
	if m.sidebar == 0 {
		if available := width - lipgloss.Width(title) - 3; available >= lipgloss.Width(m.model) || m.height < 6 {
			if available > 0 {
				header += mutedStyle.Render(" · " + ansi.Truncate(m.model, available, "…"))
			}
		} else {
			header += "\n" + mutedStyle.Render(ansi.Truncate("Model: "+m.model, width, "…"))
		}
	}
	return lipgloss.NewStyle().Padding(0, m.inset).Render(header)
}

func (m *chatTUI) View() tea.View {
	view := tea.NewView("")
	view.AltScreen, view.MouseMode = true, tea.MouseModeCellMotion
	if m.width == 0 {
		return view // wait for the initial window size
	}

	composer := ansi.Truncate(m.input.View(), m.chat.Width(), "")
	chat := composer
	if m.chat.Height() > 0 {
		chat = m.chat.View() + "\n" + composer
	}
	body := lipgloss.NewStyle().Width(m.width-m.sidebar).Padding(0, m.inset).Render(chat)
	if m.sidebar > 0 {
		sidebar := titleStyle.Render("Session") + "\n\n" + mutedStyle.Render("Model") + "\n" + m.model
		panel := lipgloss.NewStyle().Width(m.sidebar).Height(m.chat.Height()+1).
			BorderStyle(lipgloss.NormalBorder()).BorderLeft(true).BorderForeground(lipgloss.Color("245")).
			Padding(0, 1).Render(sidebar)
		body = lipgloss.JoinHorizontal(lipgloss.Top, body, panel)
	}
	if m.header != "" {
		body = m.header + "\n" + body
	}
	if m.height >= 4 {
		footer := "Enter send · PgUp/PgDn scroll · Ctrl+C quit"
		body += "\n" + mutedStyle.Padding(0, m.inset).Render(ansi.Truncate(footer, m.width-2*m.inset, ""))
	}
	view.SetContent(body)
	return view
}

// Provider text and errors are displayed as text, not terminal instructions.
func terminalText(text string) string {
	text = ansi.Strip(strings.ReplaceAll(text, "\r\n", "\n"))
	text = strings.ReplaceAll(text, "\t", "    ")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case unicode.IsControl(r):
			return -1
		default:
			return r
		}
	}, text)
}
