package isolate

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/treelane/treelane/internal/envmerge"
)

var validDBName = regexp.MustCompile(`^[a-z0-9_]{1,63}$`)

// RewriteDatabaseURL replaces the database path in postgres://, postgresql://,
// or mysql:// URLs with dbName while preserving user, password, host, port,
// and query parameters. Returns ("", false) for other schemes or invalid input.
func RewriteDatabaseURL(rawURL, dbName string) (string, bool) {
	trimmedDB := strings.TrimPrefix(strings.TrimSpace(dbName), "/")
	if rawURL == "" || trimmedDB == "" {
		return "", false
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return "", false
	}
	switch strings.ToLower(u.Scheme) {
	case "postgres", "postgresql", "mysql":
	default:
		return "", false
	}
	u.Path = "/" + trimmedDB
	u.RawPath = ""
	return u.String(), true
}

// FindBaseDatabaseURL reads DATABASE_URL from envPath, ignoring lines inside
// the treelane managed block. Returns "" if missing or unreadable.
func FindBaseDatabaseURL(envPath string) string {
	data, err := os.ReadFile(envPath)
	if err != nil {
		return ""
	}
	var found string
	inManaged := false
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if line == envmerge.BeginMarker {
			inManaged = true
			continue
		}
		if line == envmerge.EndMarker {
			inManaged = false
			continue
		}
		if inManaged {
			continue
		}
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, "export ") {
			trimmed = strings.TrimLeft(strings.TrimPrefix(trimmed, "export "), " \t")
		}
		if !strings.HasPrefix(trimmed, "DATABASE_URL=") {
			continue
		}
		val := strings.TrimSpace(strings.TrimPrefix(trimmed, "DATABASE_URL="))
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		if val != "" {
			found = val
		}
	}
	return found
}

// ProvisionDB creates dbName using the server described by baseURL.
func ProvisionDB(ctx context.Context, baseURL, dbName string) error {
	return runDBCommand(ctx, baseURL, dbName, true)
}

// DropDB drops dbName (if it exists) using the server described by baseURL.
func DropDB(ctx context.Context, baseURL, dbName string) error {
	return runDBCommand(ctx, baseURL, dbName, false)
}

func runDBCommand(ctx context.Context, baseURL, dbName string, create bool) error {
	if !validDBName.MatchString(dbName) {
		return fmt.Errorf("isolate: invalid database name %q (must match ^[a-z0-9_]{1,63}$)", dbName)
	}
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("isolate: invalid database URL %q", baseURL)
	}

	var bin, envKey string
	var args []string
	switch strings.ToLower(u.Scheme) {
	case "postgres", "postgresql":
		envKey = "PGPASSWORD"
		if create {
			bin = "createdb"
		} else {
			bin = "dropdb"
			args = append(args, "--if-exists")
		}
		args = append(args, "-h", u.Hostname())
		if p := u.Port(); p != "" {
			args = append(args, "-p", p)
		}
		if u.User != nil {
			if user := u.User.Username(); user != "" {
				args = append(args, "-U", user)
			}
		}
		args = append(args, dbName)
	case "mysql":
		bin = "mysql"
		envKey = "MYSQL_PWD"
		args = append(args, "-h", u.Hostname())
		if p := u.Port(); p != "" {
			args = append(args, "-P", p)
		}
		if u.User != nil {
			if user := u.User.Username(); user != "" {
				args = append(args, "-u", user)
			}
		}
		query := fmt.Sprintf("DROP DATABASE IF EXISTS `%s`;", dbName)
		if create {
			query = fmt.Sprintf("CREATE DATABASE IF NOT EXISTS `%s`;", dbName)
		}
		args = append(args, "-e", query)
	default:
		return fmt.Errorf("isolate: unsupported database URL scheme %q (expected postgres, postgresql, or mysql)", u.Scheme)
	}

	binPath, err := exec.LookPath(bin)
	if err != nil {
		return fmt.Errorf("isolate: %s not found in PATH: %w", bin, err)
	}

	cmd := exec.CommandContext(ctx, binPath, args...)
	if u.User != nil {
		if pass, ok := u.User.Password(); ok {
			cmd.Env = append(os.Environ(), envKey+"="+pass)
		}
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("isolate: %s %s failed: %w: %s", bin, dbName, err, msg)
		}
		return fmt.Errorf("isolate: %s %s failed: %w", bin, dbName, err)
	}
	return nil
}
