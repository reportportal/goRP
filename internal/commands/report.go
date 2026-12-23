package commands

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/urfave/cli/v3"

	gorppkg "github.com/reportportal/goRP/v5/pkg/gorp"
)

// agentName identifies gorp in the "agent" system attribute of the launches it reports.
const agentName = "gorp"

// scannerMaxLine bounds a single test2json line; output events can be larger than bufio's 64 KB default.
const scannerMaxLine = 10 * 1024 * 1024

var (
	reportCommand = &cli.Command{
		Name:  "report",
		Usage: "Reports input to report portal",
		Commands: []*cli.Command{
			reportTest2JsonCommand,
			reportAppendCommand,
			startLaunchCommand,
			startTestCommand,
			reportLogCommand,
			finishTestCommand,
			finishLaunchCommand,
		},
	}

	reportTest2JsonCommand = &cli.Command{
		Name:  "test2json",
		Usage: "Input format: test2json",
		Flags: slices.Concat(test2jsonItemFlags(), []cli.Flag{
			&cli.StringFlag{
				Name:    "launchName",
				Aliases: []string{"ln"},
				Usage:   "Launch Name",
				Sources: cli.EnvVars("LAUNCH_NAME"),
				Value:   "gorp launch",
			},
			attrFlag(
				"Launch attribute with format 'key:value'. Omitting a ':' separator will tag the launch with the value.",
			),
			&cli.StringFlag{
				Name:    "description",
				Usage:   "Launch description",
				Sources: cli.EnvVars("LAUNCH_DESCRIPTION"),
			},
			&cli.StringFlag{
				Name:    "mode",
				Usage:   "Launch mode: DEFAULT or DEBUG",
				Sources: cli.EnvVars("LAUNCH_MODE"),
				Value:   string(gorppkg.LaunchModes.Default),
			},
			&cli.StringFlag{
				Name: "launch-status",
				Usage: "Finish the launch with this status (" + strings.Join(
					launchStatusNames(),
					", ",
				) + ") " +
					"instead of the one ReportPortal computes from the tests (FAILED if any test is not PASSED, " +
					"e.g. skipped). An interrupted run is finished INTERRUPTED anyway",
				Sources: cli.EnvVars("LAUNCH_STATUS"),
			},
			&cli.BoolFlag{
				Name: "rerun",
				Usage: "Report into the latest launch with the same name instead of creating a new one " +
					"(the report fails if there is none)",
				Sources: cli.EnvVars("LAUNCH_RERUN"),
			},
			&cli.StringFlag{
				Name:    "rerun-of",
				Usage:   "UUID of the launch to rerun; implies --rerun",
				Sources: cli.EnvVars("LAUNCH_RERUN_OF"),
			},
			&cli.BoolFlag{
				Name:  "print-launch-uuid",
				Usage: "Print launch UUID and link to console",
				Value: false,
			},
			&cli.BoolFlag{
				Name:    "quality-gate-check",
				Aliases: []string{"qgc"},
				Usage:   "Check quality gate status. Exits with exit code 10 if quality gate check fails.",
				Sources: cli.EnvVars("QUALITY_GATE_CHECK"),
				Value:   false,
			},
			argQualityGateTimeout,
			argQualityGateCheckInterval,
		}),
		Action: reportTest2Json,
	}

	reportAppendCommand = &cli.Command{
		Name: "append",
		Usage: "Input format: test2json. Reports the tests into an existing launch, " +
			"without starting or finishing it (finish it with 'report finish-launch')",
		Flags:  slices.Concat([]cli.Flag{launchUUIDFlag()}, test2jsonItemFlags()),
		Action: withConfig(reportAppend),
	}
)

// test2jsonItemFlags are the flags of `report test2json` and `report append`: the input and how its
// tests are reported. The flags that describe the launch belong to `report test2json` only. A
// constructor, so that every command owns its flag instances.
func test2jsonItemFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    "file",
			Aliases: []string{"f"},
			Usage:   "File Name",
			Sources: cli.EnvVars("FILE"),
		},
		&cli.BoolFlag{
			Name:    "reportEmptyPkg",
			Aliases: []string{"ep"},
			Usage:   "Whether empty packages need to be reported. Default is false",
			Sources: cli.EnvVars("REPORT_EMPTY_PKG"),
			Value:   false,
		},
		&cli.BoolFlag{
			Name: "skipped-issue",
			Usage: "Whether skipped tests are 'To Investigate' (true, ReportPortal's default) " +
				"or 'No Defect' (false)",
			Sources: cli.EnvVars("SKIPPED_ISSUE"),
			Value:   true,
		},
		&cli.BoolFlag{
			Name: "legacy-test-items",
			Usage: "Deprecated: report tests the old way (TEST items, subtests flat under the package suite). " +
				"ReportPortal shows no statistics for such launches. Will be removed in v6",
			Sources: cli.EnvVars("LEGACY_TEST_ITEMS"),
			Value:   false,
		},
		&cli.BoolFlag{
			Name: "retries",
			Usage: "Report a test that runs again in the same input (go test -count=N, gotestsum --rerun-fails) " +
				"as a retry of its previous run: only the last run is counted. " +
				"With false every run is a test item of its own",
			Sources: cli.EnvVars("REPORT_RETRIES"),
			Value:   true,
		},
	}
}

// itemOptions are the reporter options set by test2jsonItemFlags.
func itemOptions(cmd *cli.Command) reporterOptions {
	return reporterOptions{
		reportEmpty:  cmd.Bool("reportEmptyPkg"),
		skippedIssue: cmd.Bool("skipped-issue"),
		legacyItems:  cmd.Bool("legacy-test-items"),
		retries:      cmd.Bool("retries"),
	}
}

func reportTest2Json(ctx context.Context, cmd *cli.Command) error {
	cfg, err := getConfig(cmd)
	if err != nil {
		return err
	}

	// start reporting of the launch
	launchID, launchLink, err := reportLaunch(ctx, cfg, cmd)
	if err != nil {
		return err
	}
	// check if we need to print launch UUID (and the link, if the server returned one)
	if cmd.Bool("print-launch-uuid") && launchID != "" {
		_, _ = fmt.Fprintf(cmd.Writer, "ReportPortal Launch UUID: %s\n", launchID)
		if launchLink != "" {
			_, _ = fmt.Fprintf(cmd.Writer, "ReportPortal Launch: %s\n", launchLink)
		}
	}
	// check if we need to check quality gate
	if cmd.Bool("quality-gate-check") {
		if launchID == "" {
			return cli.Exit(
				"quality gate check skipped: no launch was started, the input has no test events",
				1,
			)
		}
		qgErr := checkQualityGateInternal(ctx, launchID, cfg, cmd)
		if qgErr != nil {
			return qgErr
		}
	}

	return nil
}

// reportLaunch reports the test2json input as a new launch and returns its UUID and UI link.
func reportLaunch(
	ctx context.Context,
	cfg *clientConfig,
	cmd *cli.Command,
) (string, string, error) {
	// validate before anything is read or sent
	mode, err := test2jsonLaunchMode(cmd.String("mode"))
	if err != nil {
		return "", "", err
	}
	launchStatus, err := test2jsonLaunchStatus(cmd.String("launch-status"))
	if err != nil {
		return "", "", err
	}

	opts := itemOptions(cmd)
	opts.agentVersion = agentVersion(cmd)
	opts.attributes = cmd.StringSlice("attr")
	opts.description = cmd.String("description")
	opts.mode = mode
	opts.rerun = cmd.Bool("rerun")
	opts.rerunOf = cmd.String("rerun-of")
	opts.launchStatus = launchStatus

	rep, err := runReporter(
		ctx,
		buildReportingClient(ctx, cfg),
		cmd,
		cmd.String("launchName"),
		opts,
	)
	if err != nil {
		return "", "", err
	}
	return rep.launchUUID, rep.launchLink, nil
}

// reportAppend reports the test2json input into the existing launch of --launch-uuid. The launch is
// neither started nor finished, also not on interrupt: only the items of this command are finished.
func reportAppend(ctx context.Context, cfg *clientConfig, cmd *cli.Command) (struct{}, error) {
	rpClient := buildReportingClient(ctx, cfg)

	// the reporting API accepts items for an unknown launch and drops them later without telling the
	// client, so the launch is looked up before the input is read
	launch, err := lookUpLaunch(ctx, rpClient, cmd.String("launch-uuid"))
	if err != nil {
		return struct{}{}, err
	}

	opts := itemOptions(cmd)
	opts.existing = launch
	_, err = runReporter(ctx, rpClient, cmd, "", opts)

	return struct{}{}, err
}

// lookUpLaunch returns the launch with the given UUID, and warns when it is no longer in progress.
func lookUpLaunch(
	ctx context.Context,
	client *gorppkg.ReportingClient,
	uuid string,
) (*gorppkg.LaunchInfo, error) {
	launch, err := client.GetLaunchByUUID(ctx, uuid)
	if err != nil {
		var httpErr *gorppkg.HTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf(
				"launch %s not found: it does not exist in the project, or it is not created yet "+
					"(ReportPortal creates a launch asynchronously after 'report start-launch' returns): %w",
				uuid, err,
			)
		}
		return nil, fmt.Errorf("looking up launch %s: %w", uuid, err)
	}
	if launch.Status != launchStatusInProgress {
		slog.Warn("the launch is not in progress: ReportPortal accepts the results, "+
			"but does not update the status of a finished launch",
			"launch", uuid, "status", launch.Status)
	}
	return launch, nil
}

// runReporter feeds the input of the command (--file or stdin) to a reporter and waits until the
// reporter has finished. It returns the reporter for its results.
func runReporter(
	ctx context.Context,
	client *gorppkg.ReportingClient,
	cmd *cli.Command,
	launchName string,
	opts reporterOptions,
) (*reporter, error) {
	input := make(chan *testEvent)
	rep := newReporter(ctx, input, client, launchName, opts)

	// start reporting in a separate goroutine.
	// recvErr is written before done is closed, so it is safe to read once done is closed.
	var recvErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		recvErr = rep.receive()
	}()

	readErr := feedEventsFrom(ctx, cmd, input, done)
	close(input)
	// wait for the reporter to flush logs and finish the launch
	<-done

	// reporter errors take precedence: they are the reason the input might have been abandoned
	if recvErr != nil {
		slog.Error("input processing interrupted", "error", recvErr)
		return nil, recvErr
	}
	if readErr != nil {
		return nil, readErr
	}
	return rep, nil
}

// test2jsonLaunchMode validates the --mode value of `report test2json` (case-insensitive). ReportPortal
// answers an unknown mode with a 400; failing here names the flag and the accepted values instead.
func test2jsonLaunchMode(value string) (gorppkg.LaunchMode, error) {
	switch mode := gorppkg.LaunchMode(strings.ToUpper(strings.TrimSpace(value))); mode {
	case "":
		return gorppkg.LaunchModes.Default, nil
	case gorppkg.LaunchModes.Default, gorppkg.LaunchModes.Debug:
		return mode, nil
	default:
		return "", cli.Exit(fmt.Sprintf("invalid --mode %q: expected %s or %s",
			value, gorppkg.LaunchModes.Default, gorppkg.LaunchModes.Debug), 1)
	}
}

// launchStatuses are the statuses ReportPortal accepts for a launch (RPI-STATUS-001).
var launchStatuses = []gorppkg.Status{
	gorppkg.Statuses.Passed,
	gorppkg.Statuses.Failed,
	gorppkg.Statuses.Stopped,
	gorppkg.Statuses.Skipped,
	gorppkg.Statuses.Interrupted,
	gorppkg.Statuses.Canceled,
	gorppkg.Statuses.Info,
	gorppkg.Statuses.Warn,
}

func launchStatusNames() []string {
	names := make([]string, 0, len(launchStatuses))
	for _, s := range launchStatuses {
		names = append(names, string(s))
	}
	return names
}

// test2jsonLaunchStatus validates the --launch-status value of `report test2json` (case-insensitive). Empty
// means no status: ReportPortal computes it. An unknown status would be refused by the server with a 400
// after the whole run was reported; failing here names the flag and the accepted values instead.
func test2jsonLaunchStatus(value string) (gorppkg.Status, error) {
	status := gorppkg.Status(strings.ToUpper(strings.TrimSpace(value)))
	if status == "" || slices.Contains(launchStatuses, status) {
		return status, nil
	}
	return "", cli.Exit(fmt.Sprintf("invalid --launch-status %q: expected one of %s",
		value, strings.Join(launchStatusNames(), ", ")), 1)
}

// agentVersion is gorp's version as set on the root command ("1.2.3 (date)"), without the date.
func agentVersion(cmd *cli.Command) string {
	if fields := strings.Fields(cmd.Root().Version); len(fields) > 0 {
		return fields[0]
	}
	return "dev"
}

// feedEventsFrom feeds the reporter from the --file argument, or from stdin if it is not set.
func feedEventsFrom(
	ctx context.Context,
	cmd *cli.Command,
	input chan<- *testEvent,
	done <-chan struct{},
) error {
	if fileName := cmd.String("file"); fileName != "" {
		f, err := os.Open(filepath.Clean(fileName))
		if err != nil {
			return err
		}
		defer func() {
			if cErr := f.Close(); cErr != nil {
				slog.Error(cErr.Error())
			}
		}()
		return feedEvents(ctx, f, input, done)
	}

	return feedEvents(ctx, os.Stdin, input, done)
}

// feedEvents reads test2json events from r and sends them to the reporter.
// It stops early when the reporter has exited (done is closed) or ctx is canceled.
func feedEvents(
	ctx context.Context,
	r io.Reader,
	input chan<- *testEvent,
	done <-chan struct{},
) error {
	events, scanErr := scanEvents(ctx, r)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			return nil
		case ev, ok := <-events:
			if !ok {
				return <-scanErr
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-done:
				return nil
			case input <- ev: // send event to reporter
			}
		}
	}
}

// scanEvents decodes test2json lines from r in a separate goroutine, so that a blocked read
// (stdin without data) doesn't prevent the caller from reacting to cancellation.
// The events channel is closed when r is exhausted or ctx is canceled; the outcome is then
// available from the error channel. A goroutine blocked in Read is abandoned until r is closed
// or the process exits.
func scanEvents(ctx context.Context, r io.Reader) (<-chan *testEvent, <-chan error) {
	events := make(chan *testEvent)
	result := make(chan error, 1)

	go func() {
		var err error
		defer func() {
			result <- err
			close(events)
		}()

		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 0, bufio.MaxScanTokenSize), scannerMaxLine)
		for scanner.Scan() {
			var ev testEvent
			if jsonErr := json.Unmarshal(scanner.Bytes(), &ev); jsonErr != nil {
				// build tools may interleave plain text with the JSON stream
				slog.Warn("skipping non-JSON input line", "error", jsonErr)
				continue
			}
			select {
			case events <- &ev:
			case <-ctx.Done():
				return
			}
		}
		if scanErr := scanner.Err(); scanErr != nil {
			err = fmt.Errorf("reading input: %w", scanErr)
		}
	}()

	return events, result
}
