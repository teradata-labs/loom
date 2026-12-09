// Copyright 2026 Teradata
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	loomv1 "github.com/teradata-labs/loom/gen/go/loom/v1"
	"github.com/teradata-labs/loom/pkg/tui/client"
	"golang.org/x/term"
	"google.golang.org/grpc/metadata"
)

var (
	chatMessage string
	chatStream  bool
	chatTimeout time.Duration
)

var chatCmd = &cobra.Command{
	Use:   "chat [message]",
	Short: "Send message to agent (CLI only, no TUI)",
	Long: `Send a message to an agent and get a response in the terminal.

Examples:
  loom chat --thread sql-agent "show me all tables"
  echo "analyze this query" | loom chat --thread sql-agent
  loom chat --thread sql-agent --stream "explain the schema"
`,
	Run: runChatCommand,
}

func init() {
	chatCmd.Flags().StringVarP(&chatMessage, "message", "m", "", "Message to send (if not provided, reads from stdin or args)")
	chatCmd.Flags().BoolVar(&chatStream, "stream", false, "Stream response in real-time")
	chatCmd.Flags().DurationVar(&chatTimeout, "timeout", 5*time.Minute, "Timeout for response")
}

func runChatCommand(cmd *cobra.Command, args []string) {
	// Remote-MCP mode: chat with a deployed loom-mcp HTTP edge (no --thread;
	// the remote weaver routes). Message may come from flag/args or the REPL.
	if chatRemoteURL != "" {
		msg := chatMessage
		if msg == "" && len(args) > 0 {
			msg = strings.Join(args, " ")
		}
		if err := remoteChat(chatRemoteURL, strings.TrimSpace(msg)); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// Validate thread is specified
	if agentID == "" {
		fmt.Fprintf(os.Stderr, "Error: --thread is required for chat command\n")
		fmt.Fprintf(os.Stderr, "\nUsage: loom chat --thread <thread-id> [message]\n")
		os.Exit(1)
	}

	// Determine message source: flag > args > stdin
	var message string
	if chatMessage != "" {
		message = chatMessage
	} else if len(args) > 0 {
		message = strings.Join(args, " ")
	} else {
		// Read from stdin
		scanner := bufio.NewScanner(os.Stdin)
		var lines []string
		for scanner.Scan() {
			lines = append(lines, scanner.Text())
		}
		if err := scanner.Err(); err != nil {
			fmt.Fprintf(os.Stderr, "Error reading stdin: %v\n", err)
			os.Exit(1)
		}
		message = strings.Join(lines, "\n")
	}

	// Validate message is not empty
	message = strings.TrimSpace(message)
	if message == "" {
		fmt.Fprintf(os.Stderr, "Error: message cannot be empty\n")
		fmt.Fprintf(os.Stderr, "\nProvide a message via:\n")
		fmt.Fprintf(os.Stderr, "  - Arguments: loom chat --thread agent 'your message'\n")
		fmt.Fprintf(os.Stderr, "  - Flag: loom chat --thread agent --message 'your message'\n")
		fmt.Fprintf(os.Stderr, "  - Stdin: echo 'your message' | loom chat --thread agent\n")
		os.Exit(1)
	}

	// Connect to server
	c, err := client.NewClient(loomClientConfig())
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to connect to Loom server at %s\n", serverAddr)
		fmt.Fprintf(os.Stderr, "Error: %v\n\n", err)
		fmt.Fprintf(os.Stderr, "Make sure the server is running:\n")
		if tlsEnabled {
			fmt.Fprintf(os.Stderr, "  looms serve --config <config-with-tls>\n\n")
		} else {
			fmt.Fprintf(os.Stderr, "  looms serve\n\n")
		}
		os.Exit(1)
	}
	defer func() { _ = c.Close() }()

	// Create context with timeout
	ctx, cancel := context.WithTimeout(context.Background(), chatTimeout)
	defer cancel()

	// Report this turn's scheduling band to the server: a human at a
	// terminal is waiting on the response (interactive) only when both
	// stdin and stdout are TTYs — scripted and piped invocations are batch.
	// Edge-triggered per turn; the server never remembers it.
	origin := "batch"
	if term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())) {
		origin = "interactive"
	}
	ctx = metadata.AppendToOutgoingContext(ctx, "loom-slot-origin", origin)

	// Send message and handle response (always use StreamWeave)
	if err := streamChat(ctx, c, message); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

// stageNotice is the line `loom chat --stream` prints on stderr for a progress
// message of a stage that is one line of text: every stage but LLM generation
// and tool execution, which streamChat prints itself because they carry
// streamed content. It returns "" for a stage with no line (unspecified,
// completed, or a stage this build does not know).
func stageNotice(progress *loomv1.WeaveProgress) string {
	switch progress.GetStage() {
	case loomv1.ExecutionStage_EXECUTION_STAGE_PATTERN_SELECTION:
		return fmt.Sprintf("[Pattern Selection: %s]", progress.GetMessage())
	case loomv1.ExecutionStage_EXECUTION_STAGE_SCHEMA_DISCOVERY:
		return fmt.Sprintf("[Schema Discovery: %s]", progress.GetMessage())
	case loomv1.ExecutionStage_EXECUTION_STAGE_HUMAN_IN_THE_LOOP:
		return fmt.Sprintf("[Waiting for human input: %s]", progress.GetMessage())
	case loomv1.ExecutionStage_EXECUTION_STAGE_GUARDRAIL_CHECK:
		return fmt.Sprintf("[Guardrail Check: %s]", progress.GetMessage())
	case loomv1.ExecutionStage_EXECUTION_STAGE_SELF_CORRECTION:
		return fmt.Sprintf("[Self-Correction: %s]", progress.GetMessage())
	case loomv1.ExecutionStage_EXECUTION_STAGE_CONTEXT_FOLD:
		// The agent folded its context; the message has the figures.
		return fmt.Sprintf("[%s]", progress.GetMessage())
	case loomv1.ExecutionStage_EXECUTION_STAGE_FAILED:
		return fmt.Sprintf("[Failed: %s]", progress.GetMessage())
	default:
		return ""
	}
}

func streamChat(ctx context.Context, c *client.Client, message string) error {
	var lastMessage string
	var turnLLMCost *loomv1.LLMCost // the turn's tokens, cache buckets included
	var totalCost float64
	var costEstimated bool
	// Track streamed content length so we only print new tokens incrementally
	var streamedLen int
	var lastStreamedContent string // last PartialContent we streamed, for dedup at COMPLETED

	err := c.StreamWeave(ctx, message, sessionID, agentID, func(progress *loomv1.WeaveProgress) {
		// Capture the turn's cost and tokens from the cost report. (TokenCount
		// counts streamed chunks, not tokens: printing it showed "Tokens: 1"
		// for a 13K-token call. total_tokens leaves the prompt cache out:
		// printing it showed "Tokens: 93" next to $0.04.)
		if progress.Cost != nil && progress.Cost.TotalCostUsd > 0 {
			totalCost = progress.Cost.TotalCostUsd
			costEstimated = costEstimated || progress.Cost.GetLlmCost().GetCostEstimated()
		}
		if lc := progress.GetCost().GetLlmCost(); client.TurnTokens(lc) > 0 {
			turnLLMCost = lc
		}

		// Only show progress if --stream flag is set
		if chatStream {
			switch progress.Stage {
			case loomv1.ExecutionStage_EXECUTION_STAGE_LLM_GENERATION:
				// Stream actual LLM tokens to stdout incrementally
				if progress.PartialContent != "" && progress.IsTokenStream {
					content := progress.PartialContent
					if len(content) > streamedLen {
						fmt.Print(content[streamedLen:])
						streamedLen = len(content)
						lastStreamedContent = content
					}
				} else if progress.Message != "" {
					fmt.Fprintf(os.Stderr, "[LLM: %s]\n", progress.Message)
				}

			case loomv1.ExecutionStage_EXECUTION_STAGE_TOOL_EXECUTION:
				// Reset streamed length — new LLM generation starts after tool use
				streamedLen = 0
				// Show tool execution
				if progress.ToolName != "" {
					fmt.Fprintf(os.Stderr, "[Executing Tool: %s]\n", progress.ToolName)
				}
				if progress.Message != "" {
					fmt.Fprintf(os.Stderr, "  %s\n", progress.Message)
				}

			default:
				// Every other stage is one line (stageNotice).
				if line := stageNotice(progress); line != "" {
					fmt.Fprintln(os.Stderr, line)
				}
			}

			// Show progress percentage if available
			if progress.Progress > 0 && progress.Progress < 100 {
				fmt.Fprintf(os.Stderr, "[Progress: %d%%]\n", progress.Progress)
			}
		}

		// Always capture the final message
		if progress.Stage == loomv1.ExecutionStage_EXECUTION_STAGE_COMPLETED {
			// Get actual agent response — check multiple sources in priority order
			if progress.PartialResult != nil && progress.PartialResult.DataJson != "" {
				lastMessage = progress.PartialResult.DataJson
			} else if progress.PartialContent != "" {
				lastMessage = progress.PartialContent
			} else if progress.Message != "" && progress.Message != "Query completed successfully" {
				lastMessage = progress.Message
			}
			// If no content found anywhere, lastMessage stays empty —
			// the streamed tokens (if any) are already on stdout
		}
	})

	if err != nil {
		return fmt.Errorf("stream error: %w", err)
	}

	// Print the final message/response.
	// If we already streamed tokens, only print if the final message differs
	// (e.g., the agent produced a final summary after tool calls).
	if lastMessage != "" {
		if chatStream && lastStreamedContent != "" {
			// We already streamed content. Only print the final message
			// if it differs from what was streamed (e.g., a post-tool summary).
			if lastMessage != lastStreamedContent {
				fmt.Println()
				fmt.Println(lastMessage)
			} else {
				// Already streamed this content — just ensure trailing newline
				fmt.Println()
			}
		} else {
			fmt.Println(lastMessage)
		}
	}

	// Print session info to stderr if user provided session ID
	if sessionID != "" {
		fmt.Fprintf(os.Stderr, "\n[Session: %s]\n", sessionID)
	}

	// Print cost and token count if available
	if line := costLine(totalCost, costEstimated, turnLLMCost); line != "" {
		fmt.Fprintln(os.Stderr, line)
	}

	return nil
}

// costLine is the summary loom chat prints after a turn: its cost and every
// token it used, prompt cache included. Empty when the turn reported no tokens.
func costLine(cost float64, estimated bool, lc *loomv1.LLMCost) string {
	tokens := client.FormatTurnTokens(lc)
	if tokens == "" {
		return ""
	}
	if estimated {
		return fmt.Sprintf("[Cost: $%.6f* | Tokens: %s] (* includes an estimate: a model had no published price)", cost, tokens)
	}
	return fmt.Sprintf("[Cost: $%.6f | Tokens: %s]", cost, tokens)
}
