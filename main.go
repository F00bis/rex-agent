package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"

	openrouter "github.com/OpenRouterTeam/go-sdk"
)

func main() {
	ctx := context.Background()

	verbose := flag.Bool("verbose", false, "enable verbose logging")

	if *verbose {
		log.SetOutput(os.Stderr)
		log.SetFlags(log.LstdFlags | log.Lshortfile)
		log.Println("Verbose logging enabled")
	} else {
		log.SetOutput(os.Stdout)
		log.SetFlags(0)
		log.SetPrefix("")
	}

	client := openrouter.New(
		openrouter.WithSecurity(os.Getenv("OPENROUTER_API_KEY")),
	)

	modelName := "deepseek/deepseek-v4.1-flash-1017"

	scanner := bufio.NewScanner(os.Stdin)
	getUserInput := func() (string, bool) {
		if !scanner.Scan() {
			return "", false
		}

		return scanner.Text(), true
	}

	agent := NewAgent(*client, getUserInput, modelName, *verbose)

	workspace, err := os.Open(".")
	if err != nil {
		log.Fatalf("open startup workspace: %v", err)
	}
	defer workspace.Close()

	var tools []Tool
	for _, spec := range []struct {
		path    string
		execute func(context.Context, json.RawMessage) (string, error)
	}{
		{"./tools/glob.json", HandleGlob},
		{"./tools/grep.json", HandleGrep},
		{"./tools/read.json", newReadHandler(workspace)},
		{"./tools/apply_patch.json", newPatchHandler(workspace)},
	} {
		tool, err := NewTool(spec.path, spec.execute)
		if err != nil {
			log.Fatalf("load tool %s: %v", spec.path, err)
		}
		tools = append(tools, tool)
	}
	agent.AddTools(tools)

	if err := agent.Run(ctx); err != nil {
		fmt.Printf("Error %s\n", err)
	}
}
