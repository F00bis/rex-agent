package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"

	openrouter "github.com/OpenRouterTeam/go-sdk"
	"golang.org/x/term"
)

func main() {
	ctx := context.Background()

	verbose := flag.Bool("verbose", false, "enable verbose logging")
	flag.Parse()

	if err := run(ctx, *verbose); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, verbose bool) error {
	interactive := term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
	if !interactive && verbose {
		log.SetOutput(os.Stderr)
		log.SetFlags(log.LstdFlags | log.Lshortfile)
		log.Println("Verbose logging enabled")
	}

	client := openrouter.New(
		openrouter.WithSecurity(os.Getenv("OPENROUTER_API_KEY")),
	)

	modelName := "deepseek/deepseek-v4.1-flash-1017"

	agent := NewAgent(*client, modelName)

	workspace, err := os.Open(".")
	if err != nil {
		return fmt.Errorf("open startup workspace: %w", err)
	}
	defer workspace.Close()

	var tools []Tool
	for _, spec := range []struct {
		path    string
		execute func(context.Context, json.RawMessage) (string, error)
	}{
		{"./tools/glob.json", newGlobHandler(workspace)},
		{"./tools/grep.json", HandleGrep},
		{"./tools/read.json", newReadHandler(workspace)},
		{"./tools/apply_patch.json", newPatchHandler(workspace)},
	} {
		tool, err := NewTool(spec.path, spec.execute)
		if err != nil {
			return fmt.Errorf("load tool %s: %w", spec.path, err)
		}
		tools = append(tools, tool)
	}
	agent.AddTools(tools)
	session := newChatSession(agent.runTurn)

	if interactive {
		var logger *log.Logger
		if verbose {
			file, err := os.CreateTemp("", "rex-agent-*.log")
			if err != nil {
				return fmt.Errorf("open TUI debug log: %w", err)
			}
			defer file.Close()
			defer fmt.Fprintln(os.Stderr, "Rex Agent log:", file.Name())
			logger = log.New(file, "", log.LstdFlags)
		}
		return runChatTUI(ctx, modelName, session, logger)
	}
	var logger *log.Logger
	if verbose {
		logger = log.Default()
	}
	terminalOutput := isTerminal(os.Stdout)
	return runChatCLI(ctx, session, os.Stdin, os.Stdout, cliOptions{
		model: modelName, color: useColor(terminalOutput), rewrite: canRewriteProgress(terminalOutput), logger: logger,
	})
}
