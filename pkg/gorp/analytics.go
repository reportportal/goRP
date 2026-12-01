package gorp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	"github.com/reportportal/goRP/v5/pkg/openapi"
)

// AnalyticsDisableEnv is the environment variable that turns the usage analytics off, whatever its
// value, like in the other ReportPortal clients.
const AnalyticsDisableEnv = "AGENT_NO_ANALYTICS"

// The Google Analytics 4 stream of the ReportPortal clients. The measurement ID is the one of the Java
// and Python clients; the API secret is the one created for the Go clients ("Go agents").
const (
	analyticsMeasurementID = "G-WP57RSG8XL"
	analyticsAPISecret     = "sGJdE8MnQ2e2PIYqcWxAZw"
	analyticsEndpoint      = "https://www.google-analytics.com/mp/collect"
)

const (
	// analyticsTimeout bounds an event from its start: a run never waits longer for it
	analyticsTimeout = 3 * time.Second
	// analyticsClientName is the client_name of the events
	analyticsClientName = "goRP"
	// analyticsModulePath is the module whose version is the client_version of the events
	analyticsModulePath = "github.com/reportportal/goRP/v5"
	// analyticsStartLaunchEvent is the name of the event sent on a launch start
	analyticsStartLaunchEvent = "start_launch"
	// clientIDProperty is the key of the client ID in ~/.rp/rp.properties, a file the ReportPortal
	// clients of all languages share
	clientIDProperty = "client.id"
)

// SendLaunchStartEvent sends the anonymous usage event of a launch start to Google Analytics, like the
// other ReportPortal clients do: the names and versions of the client (goRP) and of the agent, the Go
// version, and a random client ID kept in ~/.rp/rp.properties. Nothing about the server, the project or
// the launch is sent. It does nothing when the environment variable AGENT_NO_ANALYTICS is set.
//
// It blocks until the event is answered, ctx ends or 3 s passed; run it in a goroutine and don't wait
// for it longer than the run needs. The error is for logging only: reporting must not fail because of
// it. Session.StartLaunch sends the event itself, see WithoutAnalytics. agentName and agentVersion may
// be empty.
func SendLaunchStartEvent(ctx context.Context, agentName, agentVersion string) error {
	return defaultAnalytics().send(ctx, agentName, agentVersion)
}

// analyticsSender sends the usage events. Everything it uses is a field, so that tests never reach
// Google Analytics nor the home directory.
type analyticsSender struct {
	endpoint      string
	measurementID string
	apiSecret     string
	timeout       time.Duration
	httpClient    *http.Client
	lookupEnv     func(string) (string, bool)
	// propertiesPath is the path of rp.properties
	propertiesPath func() (string, error)
}

// analyticsTransport is a copy of base (http.DefaultTransport) without keep-alives: one request per
// process, no idle connection is kept. A base that is not an *http.Transport (a program replaced
// http.DefaultTransport) gives a plain transport with the proxy of the environment.
func analyticsTransport(base http.RoundTripper) *http.Transport {
	transport, ok := base.(*http.Transport)
	if ok {
		transport = transport.Clone()
	} else {
		transport = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	transport.DisableKeepAlives = true
	return transport
}

func defaultAnalytics() *analyticsSender {
	return &analyticsSender{
		endpoint:      analyticsEndpoint,
		measurementID: analyticsMeasurementID,
		apiSecret:     analyticsAPISecret,
		timeout:       analyticsTimeout,
		// not the client of ReportPortal: its credentials must never go to Google. The transport uses
		// the proxy of the environment, like http.DefaultTransport.
		httpClient: &http.Client{
			Transport: analyticsTransport(http.DefaultTransport),
			Timeout:   analyticsTimeout,
		},
		lookupEnv:      os.LookupEnv,
		propertiesPath: rpPropertiesPath,
	}
}

// enabled reports whether events are sent: AGENT_NO_ANALYTICS is not set and the API secret is known.
func (a *analyticsSender) enabled() bool {
	if _, set := a.lookupEnv(AnalyticsDisableEnv); set {
		return false
	}
	return a.apiSecret != "" && a.measurementID != ""
}

// send sends the launch start event, see SendLaunchStartEvent.
func (a *analyticsSender) send(ctx context.Context, agentName, agentVersion string) error {
	if !a.enabled() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()

	body, err := json.Marshal(launchStartEvent(a.clientID(), agentName, agentVersion))
	if err != nil {
		return fmt.Errorf("analytics: %w", err)
	}
	query := url.Values{"measurement_id": {a.measurementID}, "api_secret": {a.apiSecret}}
	req, err := http.NewRequestWithContext(
		ctx, http.MethodPost, a.endpoint+"?"+query.Encode(), bytes.NewReader(body),
	)
	if err != nil {
		return fmt.Errorf("analytics: %w", hideURL(err))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", analyticsClientName)

	rs, err := a.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("analytics: %w", hideURL(err))
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(rs.Body, 1<<16))
		_ = rs.Body.Close()
	}()
	if rs.StatusCode < 200 || rs.StatusCode > 299 {
		return fmt.Errorf("analytics: unexpected status %s", rs.Status)
	}
	return nil
}

// hideURL drops the URL from an error of the HTTP client: its query holds the API secret.
func hideURL(err error) error {
	if urlErr := (*url.Error)(nil); errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// analyticsRun is an event sent in the background, see analyticsSender.start.
type analyticsRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// start sends the launch start event in a goroutine; nil when analytics is disabled. The event gets
// the timeout of the sender from now on.
func (a *analyticsSender) start(agentName, agentVersion string) *analyticsRun {
	if a == nil || !a.enabled() {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &analyticsRun{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(r.done)
		if err := a.send(ctx, agentName, agentVersion); err != nil {
			slog.Debug("the usage analytics event was not sent", "error", err)
		}
	}()
	return r
}

// wait waits until the event was answered, its timeout passed or ctx ended; then the request is
// canceled. When it returns, the goroutine of the event has ended. A nil run returns at once.
func (r *analyticsRun) wait(ctx context.Context) {
	if r == nil {
		return
	}
	select {
	case <-r.done:
	case <-ctx.Done():
	}
	r.cancel()
	<-r.done
}

// analyticsEvent is the body of a Google Analytics Measurement Protocol request.
type analyticsEvent struct {
	ClientID string               `json:"client_id"`
	Events   []analyticsEventItem `json:"events"`
}

type analyticsEventItem struct {
	Name   string            `json:"name"`
	Params map[string]string `json:"params"`
}

func launchStartEvent(clientID, agentName, agentVersion string) analyticsEvent {
	params := map[string]string{
		"client_name":    analyticsClientName,
		"client_version": clientVersion(debug.ReadBuildInfo()),
		"interpreter":    "Go " + strings.TrimPrefix(runtime.Version(), "go"),
	}
	if agentName != "" {
		params["agent_name"] = agentName
	}
	if agentVersion != "" {
		params["agent_version"] = agentVersion
	}
	return analyticsEvent{
		ClientID: clientID,
		Events:   []analyticsEventItem{{Name: analyticsStartLaunchEvent, Params: params}},
	}
}

// clientVersion is the version of the goRP module in the build: the main module (the gorp binary) or a
// dependency (an agent). "unknown" when the build has no version, like a `go run` or a test.
func clientVersion(info *debug.BuildInfo, ok bool) string {
	if !ok || info == nil {
		return "unknown"
	}
	version := ""
	if info.Main.Path == analyticsModulePath {
		version = info.Main.Version
	} else {
		for _, dep := range info.Deps {
			if dep.Path != analyticsModulePath {
				continue
			}
			version = dep.Version
			if dep.Replace != nil && dep.Replace.Version != "" {
				version = dep.Replace.Version
			}
			break
		}
	}
	if version == "" || version == "(devel)" {
		return "unknown"
	}
	return strings.TrimPrefix(version, "v")
}

// agentFromAttributes is the agent name and version of the system attribute "agent" (name|version) of
// a launch, like the Java client reads them; empty when there is none.
func agentFromAttributes(attributes []openapi.ItemAttributesRQ) (string, string) {
	for _, attr := range attributes {
		if !attr.GetSystem() || !strings.EqualFold(attr.GetKey(), "agent") {
			continue
		}
		if name, version, ok := strings.Cut(attr.Value, "|"); ok {
			return name, version
		}
	}
	return "", ""
}

func rpPropertiesPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".rp", "rp.properties"), nil
}

// clientID is the client ID of rp.properties. A missing one is created and added to the file, which
// keeps its other lines. On any error a new ID is used for this event only.
func (a *analyticsSender) clientID() string {
	path, err := a.propertiesPath()
	if err != nil {
		return newUUID()
	}
	content, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return newUUID()
	}
	if id := readProperty(content, clientIDProperty); id != "" {
		return id
	}

	id := newUUID()
	if len(content) > 0 && content[len(content)-1] != '\n' {
		content = append(content, '\n')
	}
	content = append(content, clientIDProperty+"="+id+"\n"...)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		slog.Debug("the analytics client ID was not stored", "error", err)
		return id
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		slog.Debug("the analytics client ID was not stored", "error", err)
	}
	return id
}

// readProperty is the value of key in a Java properties file ("key=value", "key = value", "key:value",
// "key value"); comments start with # or !, and the last of several values counts. Escapes and
// continuation lines are not supported.
func readProperty(content []byte, key string) string {
	result := ""
	for line := range strings.Lines(string(content)) {
		line = strings.TrimLeft(line, " \t\f")
		if line == "" || line[0] == '#' || line[0] == '!' {
			continue
		}
		end := strings.IndexAny(line, "=: \t\f\r\n")
		if end < 0 {
			end = len(line)
		}
		if line[:end] != key {
			continue
		}
		value := strings.TrimLeft(line[end:], " \t\f")
		if value != "" && (value[0] == '=' || value[0] == ':') {
			value = value[1:]
		}
		result = strings.TrimSpace(value)
	}
	return result
}
