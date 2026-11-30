package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/stratus/internal/app"
	"github.com/stratus/internal/ci"
	"github.com/stratus/internal/cli"
	"github.com/stratus/internal/config"
)

// version is set at build time by GoReleaser (-X main.version=...).
var version = "dev"

func main() {
	if wantsHelp(os.Args[1:]) {
		printUsage()
		return
	}

	mode, args := cli.ParseMode(os.Args[1:])
	if mode == cli.ModeCI {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		code := cli.RunCI(ctx, args, ci.DefaultRunner(), os.Stderr)
		stop()
		os.Exit(code)
	}
	if mode == cli.ModeMCP {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		code := cli.RunMCP(ctx, args, cli.MCPDeps{
			Start: ci.StartInProcess, Ready: ci.WaitReady, TempDir: ci.TempDataDir, Remove: os.RemoveAll, Version: version,
		}, os.Stdin, os.Stdout, os.Stderr)
		stop()
		os.Exit(code)
	}
	if mode == cli.ModeCheck {
		os.Exit(cli.RunCheck(args, os.Stdout, os.Stderr))
	}
	if mode.IsControl() {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		code := cli.RunControl(ctx, mode, args, cli.DefaultClientFactory, os.Stdout, os.Stderr)
		stop()
		os.Exit(code)
	}

	var (
		cfg    *config.Config
		noOpen bool
	)

	switch mode {
	case cli.ModeDev:
		fs := flag.NewFlagSet("stratus dev", flag.ExitOnError)
		cfg = config.RegisterFlags(fs)
		fs.BoolVar(&noOpen, "no-open", false, "Do not open the operator portal in the browser")
		fs.Parse(args)
	case cli.ModeServe:
		fs := flag.NewFlagSet("stratus serve", flag.ExitOnError)
		cfg = config.RegisterFlags(fs)
		fs.Parse(args)
	default:
		fmt.Fprintf(os.Stderr, "stratus: unsupported mode %q\n", mode)
		os.Exit(1)
	}

	if err := cfg.ApplyIdleTimeoutEnv(os.Getenv); err != nil {
		fmt.Fprintf(os.Stderr, "stratus: %v\n", err)
		os.Exit(1)
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "stratus: %v\n", err)
		os.Exit(1)
	}

	logger := app.NewLogger(cfg.LogLevel, cfg.LogFormat)
	application, err := app.New(*cfg, logger)
	if err != nil {
		logger.Error("startup failed", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", cfg.Port)
	portalURL := baseURL + "/_stratus/"

	if mode == cli.ModeDev {
		logger.Info("operator portal",
			"portal_url", portalURL,
			"endpoint", baseURL,
			"hint", "use `stratus serve` for headless mode",
		)
		if !noOpen {
			go waitForPortalAndOpen(portalURL, logger)
		}
	}

	if err := application.Run(ctx); err != nil {
		if err != context.Canceled {
			logger.Error("server exited with error", "error", err)
			os.Exit(1)
		}
	}

	logger.Info("shutdown complete")
}

func wantsHelp(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "-h", "--help", "help":
		return true
	default:
		return false
	}
}

func printUsage() {
	fmt.Fprint(os.Stdout, `stratus

Usage:
  stratus                       Start the emulator in developer mode and open the built-in portal
  stratus dev [flags]           Start the emulator and serve the built-in portal
  stratus serve [flags]         Start the emulator in headless mode
  stratus --port 4566           Legacy headless form, equivalent to serve

Run tests against a private, throwaway Stratus (isolated and self-cleaning):
  stratus ci [--seed DIR] -- <command> [args...]
                                Free port, fresh data dir, AWS_ENDPOINT_URL set,
                                everything removed afterwards. Exit code is the
                                command's, or 125 if Stratus failed.

Let coding agents drive Stratus (Model Context Protocol over stdio):
  stratus mcp [--start] [--endpoint URL]
                                e.g. claude mcp add stratus -- stratus mcp --start

Check a codebase before running it (reads source; nothing runs):
  stratus check [--json] [dir]  List the AWS calls it makes (boto3, JS SDK v3, Go SDK v2) that
                                Stratus does not implement, with file:line. Exits 1 if any.

Control a running Stratus (for CI and agents; output is JSON):
  stratus wait [--timeout 60s]          Block until Stratus is ready
  stratus reset [service...]            Reset all state, or only the named services
  stratus snapshot save [name]          Capture all current state
  stratus snapshot restore <name>       Return to a captured state
  stratus snapshot list                 List snapshots
  stratus snapshot delete <name>        Delete a snapshot
  stratus chaos start <file|->          Start a seeded chaos experiment (JSON)
  stratus chaos status                  Show injected faults so far
  stratus chaos stop                    Stop and print the final report
  stratus limits set <profile|file|->   Enforce AWS quotas (aws-default, strict or JSON)
  stratus limits status                 Show per-rule counts and recent throttles
  stratus limits clear                  Turn limits off
  stratus sigv4 set <strict|audit|off>  Verify AWS request signatures as AWS does
  stratus sigv4 status                  Show failures with the canonical request expected
  stratus load run [flags] -- <cmd>     Record a load run around a command, e.g. k6 run load.js
  stratus load start|status|stop|list   Drive load runs yourself (flags: --name, --limits, --chaos)
  stratus load report [run-id]          Findings (hot partitions, missing retries or queues) as Markdown
  stratus diagnose [--since 5m]         Explain recent failures (cause, next step)
  stratus advise ask messaging          Pick AWS services for a workload: questions, ranked options, an ADR
  stratus advise start|answer|assess|decide|adr|show|list   The same, step by step (see stratus advise)
  stratus advise prove <decision>       Drive each candidate with k6 under AWS's quotas
  stratus advise terraform <decision>   Terraform per option; --deploy applies it to Stratus and destroys it
  stratus clock [status]                Show the emulator clock every service reads time from
  stratus clock advance <30m|RFC3339>   Move it forward instead of sleeping; fires due schedules
  stratus clock freeze|resume           Hold the clock still, or let it run again
  Control flags go before arguments: --endpoint <url> (env STRATUS_ENDPOINT)

Common flags:
  --port <port>                 Port to listen on (default: 4566)
  --data-dir <dir>              Persistent data directory (default: ./data)
  --log-level <level>           debug, info, warn, error
  --log-format <format>         auto, json, pretty
  --seed <dir>                  Initialise an empty data dir from a snapshot dir
  --limits <profile|file>       Enforce AWS quotas from the start (env STRATUS_LIMITS)
  --sigv4 <off|audit|strict>    Verify request signatures from the start (env STRATUS_SIGV4)
  --validation <on|off>         Reject input that breaks AWS model constraints (default on; env STRATUS_VALIDATION)
  --lambda-containers <n>       Warm containers per Lambda function (default 4, env STRATUS_LAMBDA_CONTAINERS)
  --idle-timeout <duration>     Stop and clean up after this long without a request, e.g. 30m
                                (health and ready probes don't count; env STRATUS_IDLE_TIMEOUT)

Dev-only flags:
  --no-open                     Do not open the operator portal in the browser

Key endpoints:
  /_stratus/                    Built-in operator portal
  /_stratus/health              Health check
  /_stratus/operator/bootstrap  Service inventory and quick-start data
  /_stratus/control/v1/         Control API: health, ready, reset, snapshots, clock, chaos, limits, sigv4, runs, advise, diagnostics
`)
}

func waitForPortalAndOpen(portalURL string, logger interface {
	Info(string, ...any)
	Debug(string, ...any)
}) {
	client := &http.Client{Timeout: 500 * time.Millisecond}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := client.Get(portalURL)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 500 {
				if err := openBrowser(portalURL); err != nil {
					logger.Debug("browser open skipped", "error", err, "portal_url", portalURL)
				} else {
					logger.Info("opened operator portal", "portal_url", portalURL)
				}
				return
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	logger.Debug("operator portal did not become ready before browser open timeout", "portal_url", portalURL)
}

func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}
