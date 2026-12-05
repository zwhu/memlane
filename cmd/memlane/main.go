package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

const usage = `Usage: memlane [command]

  app       Open the desktop app
  daemon    Run the local Go gateway
  hook      Forward a host hook event
  mcp       Bridge stdio MCP requests to the local gateway
  setup     Manage installation and host connections
  dev       Start, inspect, open, stop, recover or sync hooks for a local runtime
`

func main() { os.Exit(runMain(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }

func runMain(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-psn_") {
		return runApp(nil, stderr)
	}
	switch args[0] {
	case "app":
		return runApp(args[1:], stderr)
	case "daemon":
		return runDaemon(ctx, args[1:], stdout, stderr)
	case "hook":
		return runHook(ctx, args[1:], stdin, stdout, stderr)
	case "mcp":
		return runMCP(ctx, args[1:], stdin, stdout, stderr)
	case "dev":
		return runDev(ctx, args[1:], stdout, stderr)
	case "setup":
		return runSetup(ctx, args[1:], stdout, stderr)
	case "doctor", "start", "generation", "connect", "verify", "repair", "stop", "version", "--version", "--cli":
		return runSetup(ctx, args, stdout, stderr)
	case "help", "--help", "-h":
		_, err := io.WriteString(stdout, usage)
		return reportError(stderr, err)
	default:
		return reportError(stderr, fmt.Errorf("unknown command %q", args[0]))
	}
}

func reportError(stderr io.Writer, err error) int {
	if err == nil {
		return 0
	}
	_, _ = fmt.Fprintln(stderr, err)
	return 1
}

func commandFlags(name string, stderr io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	return flags
}

func gatewayFlags(flags *flag.FlagSet, gatewayURL, keyFile *string) {
	flags.StringVar(gatewayURL, "gateway-url", os.Getenv("MEMLANE_GATEWAY_URL"), "loopback gateway URL")
	flags.StringVar(keyFile, "key-file", os.Getenv("MEMLANE_AGENT_KEY_FILE"), "private agent key file")
}

func parseFlags(flags *flag.FlagSet, args []string, helpOK bool) (bool, int) {
	if err := flags.Parse(args); err != nil {
		if helpOK && errors.Is(err, flag.ErrHelp) {
			return false, 0
		}
		return false, 2
	}
	return flags.NArg() == 0, 2
}

var firstNonempty = cmp.Or[string]
