package isolate

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"

	"github.com/koshou9/treelane/internal/envmerge"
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
// the treelane managed block. Returns "" if missing, unreadable, or if managed
// block markers are malformed (unclosed, nested, duplicate, or out-of-order).
func FindBaseDatabaseURL(envPath string) string {
	data, err := os.ReadFile(envPath)
	if err != nil {
		return ""
	}
	var found string
	inManaged := false
	seenBlock := false
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if line == envmerge.BeginMarker {
			if inManaged || seenBlock {
				return ""
			}
			inManaged = true
			continue
		}
		if line == envmerge.EndMarker {
			if !inManaged {
				return ""
			}
			inManaged = false
			seenBlock = true
			continue
		}
		if inManaged {
			continue
		}
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, "export") && len(trimmed) > len("export") && (trimmed[len("export")] == ' ' || trimmed[len("export")] == '\t') {
			trimmed = strings.TrimLeft(trimmed[len("export"):], " \t")
		}
		if !strings.HasPrefix(trimmed, "DATABASE_URL=") {
			continue
		}
		found = parseEnvValue(strings.TrimPrefix(trimmed, "DATABASE_URL="))
	}
	if inManaged {
		return ""
	}
	return found
}

func parseEnvValue(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	switch s[0] {
	case '\'':
		end := strings.IndexByte(s[1:], '\'')
		if end < 0 {
			return ""
		}
		rest := strings.TrimLeft(s[1+end+1:], " \t")
		if rest != "" && rest[0] != '#' {
			return ""
		}
		return s[1 : 1+end]
	case '"':
		var b strings.Builder
		closed := false
		rest := ""
		for i := 1; i < len(s); i++ {
			if s[i] == '\\' && i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '\\') {
				b.WriteByte(s[i+1])
				i++
				continue
			}
			if s[i] == '"' {
				closed = true
				rest = strings.TrimLeft(s[i+1:], " \t")
				break
			}
			b.WriteByte(s[i])
		}
		if !closed {
			return ""
		}
		if rest != "" && rest[0] != '#' {
			return ""
		}
		return b.String()
	default:
		for i := 0; i < len(s); i++ {
			if s[i] == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
				s = s[:i]
				break
			}
		}
		return strings.TrimSpace(s)
	}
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
		return errors.New("isolate: invalid database URL (expected valid URL with host)")
	}

	scheme := strings.ToLower(u.Scheme)
	query := u.Query()
	var bin, envKey string
	var args []string
	extraEnv := map[string]string{}
	switch scheme {
	case "postgres", "postgresql":
		envKey = "PGPASSWORD"
		if create {
			bin = "createdb"
		} else {
			bin = "dropdb"
			args = append(args, "--if-exists")
		}
		args = append(args, "-w", "-h", u.Hostname())
		if p := u.Port(); p != "" {
			args = append(args, "-p", p)
		}
		if u.User != nil {
			if user := u.User.Username(); user != "" {
				args = append(args, "-U", user)
			}
		}
		args = append(args, dbName)
		for param, pgEnv := range map[string]string{
			"sslmode":         "PGSSLMODE",
			"sslrootcert":     "PGSSLROOTCERT",
			"sslcert":         "PGSSLCERT",
			"sslkey":          "PGSSLKEY",
			"connect_timeout": "PGCONNECT_TIMEOUT",
		} {
			if v := query.Get(param); v != "" {
				extraEnv[pgEnv] = v
			}
		}
	case "mysql":
		bin = "mysql"
		envKey = "MYSQL_PWD"
		args = append(args, "-h", u.Hostname())
		if p := u.Port(); p != "" {
			args = append(args, "--protocol=TCP", "-P", p)
		}
	default:
		return fmt.Errorf("isolate: unsupported database URL scheme %q (expected postgres, postgresql, or mysql)", u.Scheme)
	}

	binPath, err := exec.LookPath(bin)
	if err != nil {
		return fmt.Errorf("isolate: %s not found in PATH: %w", bin, err)
	}

	if scheme == "mysql" {
		if sslMode := query.Get("ssl-mode"); sslMode != "" {
			args = append(args, mysqlSSLArgs(ctx, binPath, sslMode)...)
		}
		if u.User != nil {
			if user := u.User.Username(); user != "" {
				args = append(args, "-u", user)
			}
		}
		sqlStmt := fmt.Sprintf("DROP DATABASE IF EXISTS `%s`;", dbName)
		if create {
			sqlStmt = fmt.Sprintf("CREATE DATABASE IF NOT EXISTS `%s`;", dbName)
		}
		args = append(args, "-e", sqlStmt)
	}

	cmd := exec.CommandContext(ctx, binPath, args...)
	if u.User != nil {
		if pass, ok := u.User.Password(); ok {
			extraEnv[envKey] = pass
		}
	}
	if len(extraEnv) > 0 {
		cmd.Env = mergeEnv(os.Environ(), extraEnv)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if create && (scheme == "postgres" || scheme == "postgresql") &&
			strings.Contains(strings.ToLower(msg), fmt.Sprintf("database %q already exists", strings.ToLower(dbName))) {
			return nil
		}
		if msg != "" {
			return fmt.Errorf("isolate: %s %s failed: %w: %s", bin, dbName, err, msg)
		}
		return fmt.Errorf("isolate: %s %s failed: %w", bin, dbName, err)
	}
	return nil
}

func mysqlSSLArgs(ctx context.Context, binPath, sslMode string) []string {
	verOut, err := exec.CommandContext(ctx, binPath, "--version").CombinedOutput()
	if err == nil && strings.Contains(strings.ToLower(string(verOut)), "mariadb") {
		switch strings.ToLower(sslMode) {
		case "disabled":
			return []string{"--skip-ssl"}
		case "required":
			return []string{"--ssl"}
		case "verify_ca", "verify_identity":
			return []string{"--ssl", "--ssl-verify-server-cert"}
		case "preferred":
			return nil
		}
	}
	return []string{"--ssl-mode=" + sslMode}
}

func mergeEnv(base []string, overrides map[string]string) []string {
	return mergeEnvForOS(base, overrides, runtime.GOOS == "windows")
}

func mergeEnvForOS(base []string, overrides map[string]string, caseInsensitive bool) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok && hasEnvKey(overrides, k, caseInsensitive) {
			continue
		}
		out = append(out, entry)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

func hasEnvKey(overrides map[string]string, key string, caseInsensitive bool) bool {
	if !caseInsensitive {
		_, ok := overrides[key]
		return ok
	}
	for k := range overrides {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}
