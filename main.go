package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/urfave/cli/v3"

	rp "github.com/reportportal/goRP/v6/internal/commands"
)

var (
	version = "dev"
	date    = "unknown"
)

func main() {
	root := cli.Command{
		Name:                  "gorp",
		Usage:                 "ReportPortal CLI Client",
		EnableShellCompletion: true,
		Version:               fmt.Sprintf("%s (%s)", version, date),
		Authors:               []any{"Andrei Varabyeu <andrei.varabyeu@gmail.com>"},
		Before: func(ctx context.Context, cmd *cli.Command) (context.Context, error) {
			// configure logging
			var level slog.Level
			if err := level.UnmarshalText([]byte(cmd.String("log-level"))); err != nil {
				return ctx, err
			}
			slog.SetDefault(slog.New(
				slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
					Level: level,
					// source locations are only useful when debugging
					AddSource: level <= slog.LevelDebug,
				}),
			))

			return ctx, nil
		},
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "config",
				Usage:   "Configuration file (default: ~/.gorp)",
				Sources: cli.EnvVars("GORP_CONFIG"),
			},
			&cli.StringFlag{
				Name:    "api-key",
				Aliases: []string{"u"},
				Usage:   "API Key (user token)",
				Sources: cli.EnvVars("GORP_API_KEY"),
			},
			&cli.StringFlag{
				Name:    "project",
				Aliases: []string{"p"},
				Usage:   "ReportPortal Project Name",
				Sources: cli.EnvVars("GORP_PROJECT"),
			},

			&cli.StringFlag{
				Name:    "host",
				Usage:   "ReportPortal Server Name",
				Sources: cli.EnvVars("GORP_HOST"),
			},
			&cli.StringFlag{
				Name:  "log-level",
				Usage: "Logging level (debug, info, warn, error)",
				Value: "info",
			},
		},
		Commands: rp.RootCommand,
	}

	defer func() {
		if r := recover(); r != nil {
			slog.Error(fmt.Sprintf("panic: %v", r))
			os.Exit(1)
		}
	}()

	// cancel the context on Ctrl-C/SIGTERM so in-flight work can wind down (e.g. finish the launch)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		stop() // restore default behavior, so a second Ctrl-C terminates immediately
	}()

	if err := root.Run(ctx, os.Args); err != nil {
		slog.Error(err.Error())
		//nolint:gocritic // exitAfterDefer: stop() only restores signal handling
		os.Exit(1)
	}
}
