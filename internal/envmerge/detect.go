package envmerge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// StackInfo summarizes the detected runtime stack, frameworks, Compose
// manifest, and SQLite database files for a project directory.
type StackInfo struct {
	Primary     string   `json:"primary"`
	Frameworks  []string `json:"frameworks"`
	HasCompose  bool     `json:"has_compose"`
	ComposeFile string   `json:"compose_file,omitempty"`
	HasSQLite   bool     `json:"has_sqlite"`
	SQLiteFiles []string `json:"sqlite_files,omitempty"`
}

const maxDirScanEntries = 1024

var composeCandidates = []string{
	"docker-compose.yml",
	"docker-compose.yaml",
	"compose.yml",
	"compose.yaml",
}

var sqliteDataDirs = []string{
	"data",
	"db",
	"database",
	"storage",
	"var",
	"prisma",
	"sqlite",
	"instance",
}

var knownNodeFrameworks = []string{
	"next",
	"vite",
	"vitest",
}

type packageJSON struct {
	Dependencies    map[string]json.RawMessage `json:"dependencies"`
	DevDependencies map[string]json.RawMessage `json:"devDependencies"`
}

// Detect inspects dir with bounded, zero-config heuristics and returns a
// best-effort StackInfo. Missing or unreadable files are ignored.
func Detect(dir string) StackInfo {
	info := StackInfo{
		Primary:    "unknown",
		Frameworks: []string{},
	}
	if dir == "" {
		return info
	}
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return info
	}

	frameworkSet := make(map[string]struct{})

	hasPackageJSON := fileExists(filepath.Join(dir, "package.json"))
	hasPNPMWorkspace := fileExists(filepath.Join(dir, "pnpm-workspace.yaml"))
	if hasPNPMWorkspace {
		frameworkSet["pnpm-workspace"] = struct{}{}
	}
	if hasPackageJSON {
		for _, fw := range detectNodeFrameworks(filepath.Join(dir, "package.json")) {
			frameworkSet[fw] = struct{}{}
		}
	}

	hasNode := hasPackageJSON || hasPNPMWorkspace
	hasPython := fileExists(filepath.Join(dir, "pyproject.toml")) || fileExists(filepath.Join(dir, "requirements.txt"))
	hasGo := fileExists(filepath.Join(dir, "go.mod"))
	hasRust := fileExists(filepath.Join(dir, "Cargo.toml"))

	for _, candidate := range composeCandidates {
		if fileExists(filepath.Join(dir, candidate)) {
			info.HasCompose = true
			info.ComposeFile = candidate
			break
		}
	}

	sqliteFiles := detectSQLiteFiles(dir)
	if len(sqliteFiles) > 0 {
		info.HasSQLite = true
		info.SQLiteFiles = sqliteFiles
	}

	if len(frameworkSet) > 0 {
		info.Frameworks = make([]string, 0, len(frameworkSet))
		for fw := range frameworkSet {
			info.Frameworks = append(info.Frameworks, fw)
		}
		sort.Strings(info.Frameworks)
	}

	switch {
	case hasNode:
		info.Primary = "node"
	case hasGo:
		info.Primary = "go"
	case hasPython:
		info.Primary = "python"
	case hasRust:
		info.Primary = "rust"
	case info.HasCompose:
		info.Primary = "docker"
	default:
		info.Primary = "unknown"
	}

	return info
}

func detectNodeFrameworks(pkgPath string) []string {
	raw, err := os.ReadFile(pkgPath)
	if err != nil {
		return nil
	}
	var pkg packageJSON
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return nil
	}
	var found []string
	for _, name := range knownNodeFrameworks {
		_, inDeps := pkg.Dependencies[name]
		_, inDev := pkg.DevDependencies[name]
		if inDeps || inDev {
			found = append(found, name)
		}
	}
	return found
}

func detectSQLiteFiles(root string) []string {
	seen := make(map[string]struct{})
	var files []string

	scan := func(dir, relPrefix string) {
		f, err := os.Open(dir)
		if err != nil {
			return
		}
		defer f.Close()

		entries, err := f.ReadDir(maxDirScanEntries)
		if err != nil && len(entries) == 0 {
			return
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if !isSQLiteFilename(name) {
				continue
			}
			rel := name
			if relPrefix != "" {
				rel = relPrefix + "/" + name
			}
			if _, ok := seen[rel]; !ok {
				seen[rel] = struct{}{}
				files = append(files, rel)
			}
		}
	}

	scan(root, "")
	for _, sub := range sqliteDataDirs {
		subPath := filepath.Join(root, sub)
		st, err := os.Stat(subPath)
		if err != nil || !st.IsDir() {
			continue
		}
		scan(subPath, sub)
	}

	sort.Strings(files)
	return files
}

func isSQLiteFilename(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return ext == ".db" || ext == ".sqlite" || ext == ".sqlite3"
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}
