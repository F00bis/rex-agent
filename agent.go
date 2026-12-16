package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"

	openrouter "github.com/OpenRouterTeam/go-sdk"
	"github.com/OpenRouterTeam/go-sdk/models/components"
)

type Agent struct {
	client       openrouter.OpenRouter
	model        string
	getUserInput func() (string, bool)
	verbose      bool
	definitions  []components.ChatFunctionTool
	handlers     map[string]func(context.Context, json.RawMessage) (string, error)
}

func NewAgent(client openrouter.OpenRouter, getUserMessage func() (string, bool), model string, verbose bool) *Agent {
	return &Agent{
		client:       client,
		getUserInput: getUserMessage,
		model:        model,
		verbose:      verbose,
	}
}

func (a *Agent) AddTools(tools []Tool) {
	a.definitions = make([]components.ChatFunctionTool, 0, len(tools))
	a.handlers = make(map[string]func(context.Context, json.RawMessage) (string, error), len(tools))
	for _, tool := range tools {
		a.definitions = append(a.definitions, tool.Definition)
		a.handlers[tool.Definition.ChatFunctionToolFunction.Function.Name] = tool.Execute
	}
}

func (a *Agent) Run(ctx context.Context) error {
	conversation := []components.ChatMessages{}
	out := os.Stdout
	terminalOutput := isTerminal(out)
	interactive := terminalOutput && isTerminal(os.Stdin)
	color := useColor(terminalOutput)
	rewrite := canRewriteProgress(terminalOutput)
	userLabel := colorLabel("You", userColor, color)
	rexLabel := colorLabel("rex", rexColor, color)

	if a.verbose {
		log.Println("Starting chat session...")
	}

	fmt.Fprintf(out, "Chatting with %s\n", a.model)

	for {
		if interactive {
			fmt.Fprintf(out, "%s: ", userLabel)
		} else {
			fmt.Fprintf(out, "%s:\n", userLabel)
		}

		userMessage, ok := a.getUserInput()

		if !ok {
			if a.verbose {
				log.Println("User input ended. Exiting loop")
			}

			break
		}

		if userMessage == "" {
			if a.verbose {
				log.Println("Skipping empty message")
			}
		}

		if a.verbose {
			log.Printf("User message received %q", userMessage)
		}

		conversation = append(conversation, userChatMessage(userMessage))

		if a.verbose {
			log.Println("Sending message to provider...")
		}

		events := make(chan turnEvent, 64)
		done := make(chan struct{})
		go func() {
			defer close(done)
			renderTurn(out, events, rexLabel, rewrite)
		}()

		nextConversation, err := a.runTurn(ctx, conversation, func(event turnEvent) {
			events <- event
		})
		close(events)
		<-done

		if err != nil {
			if a.verbose {
				log.Printf("Error during inference")
			}
			return err
		}

		conversation = nextConversation
	}

	if a.verbose {
		log.Println("Ending chat session")
	}

	return nil
}

func userChatMessage(text string) components.ChatMessages {
	return components.CreateChatMessagesUser(components.ChatUserMessage{
		Content: components.CreateChatUserMessageContentStr(text),
		Role:    components.ChatUserMessageRoleUser,
	})
}

func (a *Agent) RunInference(ctx context.Context, conversation []components.ChatMessages, onDelta func(string)) (components.ChatAssistantMessage, error) {
	return a.runInference(ctx, conversation, textEvents(onDelta))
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

type turnEventKind uint8

const (
	turnText turnEventKind = iota
	turnModelWait
	turnToolStarted
	turnToolFailed
	turnToolHandoff
	turnSummary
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
}

func textEvents(onDelta func(string)) func(turnEvent) {
	return func(event turnEvent) {
		if event.kind == turnText && onDelta != nil {
			onDelta(event.text)
		}
	}
}

func (a *Agent) runInference(ctx context.Context, conversation []components.ChatMessages, emit func(turnEvent)) (components.ChatAssistantMessage, error) {
	res, err := a.client.Chat.Send(ctx, components.ChatRequest{
		Model:    &a.model,
		Messages: conversation,
		Stream:   new(true),
		Tools:    a.definitions,
	}, nil)

	if err != nil {
		return components.ChatAssistantMessage{}, fmt.Errorf("Error on inference start: %w", err)
	}

	if res == nil || res.EventStream == nil {
		return components.ChatAssistantMessage{}, fmt.Errorf("Expected a streaming response")
	}

	stream := res.EventStream
	defer stream.Close()

	var text strings.Builder
	var calls []components.ChatToolCall
	positions := make(map[int64]int)

	for stream.Next() {
		event := stream.Value()

		if event == nil {
			continue
		}

		chunk := event.Data

		if chunk.Error != nil {
			return components.ChatAssistantMessage{}, fmt.Errorf("Error from provider: %s", chunk.Error.Message)
		}

		for _, choice := range chunk.Choices {
			if choice.Index != 0 {
				continue
			}

			if emit != nil {
				for _, detail := range choice.Delta.ReasoningDetails {
					summary := detail.ReasoningDetailSummary
					if summary == nil || summary.Summary == "" {
						continue
					}
					var key summaryKey
					if summary.Index != nil {
						key.index, key.hasIndex = *summary.Index, true
					} else if id, ok := summary.ID.Get(); ok && id != nil {
						key.id = *id
					}
					emit(turnEvent{kind: turnSummary, summary: thinkingSummary{text: summary.Summary, key: key}})
				}
			}

			if delta, ok := choice.Delta.Content.Get(); ok && delta != nil {
				text.WriteString(*delta)

				if emit != nil {
					emit(turnEvent{kind: turnText, text: *delta})
				}
			}

			for _, delta := range choice.Delta.ToolCalls {
				pos, exists := positions[delta.Index]

				if !exists {
					pos = len(calls)
					positions[delta.Index] = pos
					calls = append(calls, components.ChatToolCall{
						Type: components.ChatToolCallTypeFunction,
					})
				}

				call := &calls[pos]

				if delta.ID != nil {
					call.ID = *delta.ID
				}

				if delta.Function != nil {
					if delta.Function.Name != nil {
						call.Function.Name += *delta.Function.Name
					}

					if delta.Function.Arguments != nil {
						call.Function.Arguments += *delta.Function.Arguments
					}
				}
			}
		}
	}

	if err := stream.Err(); err != nil {
		return components.ChatAssistantMessage{}, fmt.Errorf("inference stream error: %w", err)
	}

	message := components.ChatAssistantMessage{
		Role:      components.ChatAssistantMessageRoleAssistant,
		ToolCalls: calls,
	}

	if text.Len() > 0 {
		content := components.CreateChatAssistantMessageContentStr(text.String())
		message.Content.Set(&content)
	}

	return message, nil
}

func (a *Agent) RunTurn(ctx context.Context, conversation []components.ChatMessages, onDelta func(string)) ([]components.ChatMessages, error) {
	return a.runTurn(ctx, conversation, textEvents(onDelta))
}

func (a *Agent) runTurn(ctx context.Context, conversation []components.ChatMessages, emit func(turnEvent)) ([]components.ChatMessages, error) {
	modelEvent := turnModelWait
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		emit(turnEvent{kind: modelEvent})
		message, err := a.runInference(ctx, conversation, emit)

		if err != nil {
			return nil, err
		}

		conversation = append(conversation, components.CreateChatMessagesAssistant(message))

		if len(message.ToolCalls) == 0 {
			return conversation, nil
		}

		for i, call := range message.ToolCalls {
			if err := ctx.Err(); err != nil {
				return nil, err
			}

			handler, exists := a.handlers[call.Function.Name]
			event := turnEvent{tool: call.Function.Name, position: i + 1, total: len(message.ToolCalls)}

			var result string
			args := json.RawMessage(call.Function.Arguments)

			switch {
			case !exists || handler == nil:
				result = fmt.Sprintf("Tool error: unknown tool %q", call.Function.Name)
				event.reason = "unknown tool"
			case !json.Valid(args):
				result = "Tool error: arguments must be valid JSON"
				event.reason = "invalid arguments"
			default:
				event.kind = turnToolStarted
				event.detail = toolProgressDetail(event.tool, args)
				emit(event)
				output, err := handler(ctx, args)

				if err != nil {
					result = fmt.Sprintf("Tool error: %v", err)
					event.reason = "tool returned an error"
				} else {
					result = output
				}
			}
			if event.reason != "" {
				event.kind = turnToolFailed
				emit(event)
			}

			toolMessage := components.CreateChatMessagesTool(
				components.ChatToolMessage{
					Role:       components.ChatToolMessageRoleTool,
					ToolCallID: call.ID,
					Content:    components.CreateChatToolMessageContentStr(result),
				},
			)

			conversation = append(conversation, toolMessage)
		}
		modelEvent = turnToolHandoff
	}
}
