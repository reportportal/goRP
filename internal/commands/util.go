package commands

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"

	"github.com/urfave/cli/v3"

	gorppkg "github.com/reportportal/goRP/v6/pkg/gorp"
	"github.com/reportportal/goRP/v6/pkg/openapi"
)

var (
	errHostNotSet     = errors.New("host is not set")
	errProjectNotSet  = errors.New("project is not set")
	errApiKeyNotSet   = errors.New("api key is not set")
	errNoEntryID      = errors.New("response does not contain an entry id")
	errConfigNotFound = errors.New("config file not found")
)

// entryID returns the ID of a created entry or an error if the server did not return one.
func entryID(rs *openapi.EntryCreatedAsyncRS) (string, error) {
	if id := rs.GetId(); id != "" {
		return id, nil
	}

	return "", errNoEntryID
}

// printEntryID writes the ID of a created entry to cmd.Writer and returns it.
func printEntryID(cmd *cli.Command, rs *openapi.EntryCreatedAsyncRS) (string, error) {
	id, err := entryID(rs)
	if err != nil {
		return "", err
	}
	_, _ = fmt.Fprintln(cmd.Writer, id)

	return id, nil
}

// parseAttributes converts 'key:value' arguments to attributes. An argument without ':' becomes
// an attribute with just the value.
func parseAttributes(attrArgs []string) []openapi.ItemAttributesRQ {
	if len(attrArgs) == 0 {
		return nil
	}
	attrs := make([]openapi.ItemAttributesRQ, len(attrArgs))
	for i, raw := range attrArgs {
		attr := openapi.ItemAttributesRQ{System: openapi.PtrBool(false)}
		if key, value, ok := strings.Cut(raw, ":"); ok {
			attr.SetKey(key)
			attr.SetValue(value)
		} else {
			attr.SetValue(raw)
		}
		attrs[i] = attr
	}

	return attrs
}

// limitAttributes returns the user's attributes followed by the system ones, within the server's limits:
// at most gorppkg.MaxAttributes in all (RPI-LIMIT-003), keys and values cut to gorppkg.MaxAttributeLength.
// The system attributes are always kept; the user's attributes past the limit are dropped with a warning.
func limitAttributes(user, system []openapi.ItemAttributesRQ) []openapi.ItemAttributesRQ {
	if keep := max(gorppkg.MaxAttributes-len(system), 0); len(user) > keep {
		slog.Warn(
			"too many attributes, the ones past the limit are not sent",
			"limit",
			gorppkg.MaxAttributes,
			"given",
			len(user)+len(system),
			"dropped",
			len(user)-keep,
		)
		user = user[:keep]
	}

	// only the user's attributes are cut: the system ones are gorp's own and fit
	return append(gorppkg.TruncateAttributes(slices.Clip(user)), system...)
}

// cutLaunchName cuts a launch name to what the server accepts (RPI-LIMIT-001).
func cutLaunchName(name string) string {
	return cutName("launch", name, gorppkg.MaxLaunchNameLength)
}

// cutItemName cuts a test item name to what the server accepts (RPI-LIMIT-001).
func cutItemName(name string) string {
	return cutName("item", name, gorppkg.MaxItemNameLength)
}

func cutName(kind, name string, limit int) string {
	cut := gorppkg.Truncate(name, limit)
	if cut != name {
		slog.Debug("name cut to the server limit", "kind", kind, "limit", limit, "name", cut)
	}

	return cut
}

func checkStdinEmpty() error {
	fi, statErr := os.Stdin.Stat()
	if statErr != nil {
		return cli.Exit(fmt.Errorf("failed to get stdin stat: %w", statErr), 1)
	}
	if fi.Mode()&os.ModeCharDevice != 0 {
		// os.Stdin is attached to a terminal without redirection.
		// Pipes report size 0 until the writer produces output, so size can't be used here.
		return cli.Exit("No input detected on stdin. Exiting...", 1)
	}
	return nil
}

func validateConfig(cfg *clientConfig) error {
	if cfg.ApiKey == "" {
		return errApiKeyNotSet
	}

	if cfg.Project == "" {
		return errProjectNotSet
	}

	if cfg.URL == "" {
		return errHostNotSet
	}

	return nil
}

func answerYes(answer string) bool {
	lower := strings.ToLower(answer)

	return lower == "y" || lower == "yes"
}

func configFilePresent(path string) bool {
	_, err := os.Stat(path)

	return !os.IsNotExist(err)
}

// configFilePath returns the configuration file: the one from --config / GORP_CONFIG, or ~/.gorp.
func configFilePath(c *cli.Command) string {
	if path := c.String("config"); path != "" {
		return path
	}

	return filepath.Join(getHomeDir(), ".gorp")
}

func getHomeDir() string {
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	curUser, err := user.Current()
	if err != nil {
		// well, sheesh
		return "."
	}

	return curUser.HomeDir
}
