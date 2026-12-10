package main

import (
	"fmt"
	"io"
	"os"

	"github.com/mark3labs/mcp-go/server"
)

const usage = `Usage:
  taskwondo-mcp         run the MCP server over stdio (Claude Code, Claude Desktop)
  taskwondo-mcp serve   run the remote MCP server over Streamable HTTP
`

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

func run(args []string, stderr io.Writer) int {
	switch {
	case len(args) == 0:
		s := newMCPServer(modeStdio, &toolSession{}, newStdioCredentials())
		if err := server.ServeStdio(s); err != nil {
			fmt.Fprintf(stderr, "Server error: %v\n", err)
			return 1
		}
		return 0
	case len(args) == 1 && args[0] == "serve":
		if err := runServe(os.Getenv); err != nil {
			return 1
		}
		return 0
	default:
		fmt.Fprint(stderr, usage)
		return 2
	}
}
