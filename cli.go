package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
)

type cliOptions struct {
	model       string
	interactive bool
	color       bool
	rewrite     bool
	logger      *log.Logger
}

func runChatCLI(ctx context.Context, session chatSession, in io.Reader, out io.Writer, opts cliOptions) error {
	userLabel := colorLabel("You", userColor, opts.color)
	rexLabel := colorLabel("rex", rexColor, opts.color)
	if opts.logger != nil {
		opts.logger.Println("Starting chat session...")
		defer opts.logger.Println("Ending chat session")
	}
	fmt.Fprintf(out, "Chatting with %s\n", opts.model)
	scanner := bufio.NewScanner(in)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if opts.interactive {
			fmt.Fprintf(out, "%s: ", userLabel)
		} else {
			fmt.Fprintf(out, "%s:\n", userLabel)
		}
		if !scanner.Scan() {
			if err := scanner.Err(); err != nil {
				return fmt.Errorf("read chat input: %w", err)
			}
			if opts.logger != nil {
				opts.logger.Println("User input ended. Exiting loop")
			}
			return nil
		}
		text := scanner.Text()
		if opts.logger != nil {
			opts.logger.Printf("User message received %q", text)
			opts.logger.Println("Submitting chat turn...")
		}
		events, err := session.Submit(ctx, text)
		if err != nil {
			return err
		}
		if err := renderTurn(out, events, rexLabel, opts.rewrite); err != nil {
			if opts.logger != nil {
				opts.logger.Printf("Turn ended: %v", err)
			}
			return err
		}
	}
}
