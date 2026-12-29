package migrations

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"testing"
)

var cnMigrationFilenameRe = regexp.MustCompile(`^cn_[0-9]{4,}_[a-z0-9_]+\.(up|down)\.sql$`)

func cnMigrationFilesForLint(t *testing.T, pattern string) []string {
	t.Helper()

	dir := realCNDir(t)
	files, err := filepath.Glob(filepath.Join(dir, pattern))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatalf("no CN migration files matched %s in %s", pattern, dir)
	}
	sort.Strings(files)
	return files
}

func realCNDir(t *testing.T) string {
	t.Helper()

	dir := filepath.Join(filepath.Dir(realMigrationsDir(t)), cnMigrationsDirName)
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Fatalf("CN migrations dir not at %s", dir)
	}
	return dir
}

func TestCNMigrationFilenamesUseDedicatedPrefix(t *testing.T) {
	for _, file := range cnMigrationFilesForLint(t, "*.sql") {
		base := filepath.Base(file)
		if !cnMigrationFilenameRe.MatchString(base) {
			t.Errorf("CN migration %s must match cn_XXXX_<description>.{up,down}.sql", base)
		}
		if _, _, ok := splitMigrationFilename(base); !ok {
			t.Errorf("CN migration %s must end with .up.sql or .down.sql", base)
		}
	}
}

func TestCNMigrationFilesHaveMatchingDirectionsAndUniqueNumbers(t *testing.T) {
	files := cnMigrationFilesForLint(t, "*.sql")

	directionsByStem := make(map[string]map[string]bool)
	stemByNumber := make(map[int]string)
	for _, file := range files {
		base := filepath.Base(file)
		stem, direction, ok := splitMigrationFilename(base)
		if !ok {
			continue
		}
		if directionsByStem[stem] == nil {
			directionsByStem[stem] = make(map[string]bool)
		}
		directionsByStem[stem][direction] = true

		number, ok := cnNumericPrefix(stem)
		if !ok {
			t.Errorf("CN migration %s has no cn_<number>_ prefix", base)
			continue
		}
		if previous, exists := stemByNumber[number]; exists && previous != stem {
			t.Errorf("CN migrations %s and %s share numeric prefix %d", previous, stem, number)
			continue
		}
		stemByNumber[number] = stem
	}

	for stem, directions := range directionsByStem {
		if !directions["up"] || !directions["down"] {
			t.Errorf("CN migration %s must have both .up.sql and .down.sql files", stem)
		}
	}
}

func TestCNMigrationsDoNotUseForeignKeys(t *testing.T) {
	for _, file := range cnMigrationFilesForLint(t, "*.up.sql") {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		if reason := checkMigrationNoForeignKeys(string(raw)); reason != "" {
			t.Errorf("%s: %s", filepath.Base(file), reason)
		}
	}
}

func TestCNMigrationsRunAfterUpstreamOnUpAndBeforeUpstreamOnDown(t *testing.T) {
	// go test runs in the package directory, whose ancestors include the Go
	// package itself named "migrations". Chdir to the server module root so
	// ResolveDir picks server/migrations as it does at runtime.
	t.Chdir(filepath.Join("..", ".."))

	upstreamDir, err := ResolveDir()
	if err != nil {
		t.Fatal(err)
	}
	cnDir, ok, err := ResolveCNDir()
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("CN migrations directory not found")
	}

	assertChannelOrder := func(direction string, wantCNFirst bool) {
		t.Helper()
		files, err := Files(direction)
		if err != nil {
			t.Fatal(err)
		}
		if len(files) == 0 {
			t.Fatalf("Files(%q) returned no files", direction)
		}

		seenCN := false
		seenUpstreamAfterCN := false
		for _, file := range files {
			switch filepath.Dir(file) {
			case cnDir:
				seenCN = true
			case upstreamDir:
				if seenCN && !wantCNFirst {
					seenUpstreamAfterCN = true
				}
				if !seenCN && wantCNFirst {
					seenUpstreamAfterCN = true
				}
			default:
				t.Fatalf("Files(%q) returned unexpected path %s", direction, file)
			}
		}
		if !seenCN {
			t.Fatalf("Files(%q) did not include CN migrations", direction)
		}
		if seenUpstreamAfterCN {
			t.Fatalf("Files(%q) has wrong channel order (wantCNFirst=%v): %v", direction, wantCNFirst, files)
		}
	}

	assertChannelOrder("up", false)
	assertChannelOrder("down", true)
}

func TestAllVersionsIncludesCNMigrations(t *testing.T) {
	t.Chdir(filepath.Join("..", ".."))

	upFiles, err := Files("up")
	if err != nil {
		t.Fatal(err)
	}
	versions, err := AllVersions()
	if err != nil {
		t.Fatal(err)
	}
	have := make(map[string]bool, len(versions))
	for _, version := range versions {
		have[version] = true
	}
	for _, file := range upFiles {
		version := ExtractVersion(file)
		if !have[version] {
			t.Errorf("AllVersions missing %q", version)
		}
	}
}

func TestSortCNFilesOrdersByCNNumber(t *testing.T) {
	dir := filepath.Join("server", "migrations_cn")
	files := func(names ...string) []string {
		out := make([]string, len(names))
		for i, name := range names {
			out[i] = filepath.Join(dir, name)
		}
		return out
	}
	up := files(
		"cn_9999_e.up.sql",
		"cn_10000_h.up.sql",
		"cn_0002_b.up.sql",
		"cn_0001_c.up.sql",
		"cn_0001_a.up.sql",
	)
	wantUp := files(
		"cn_0001_a.up.sql",
		"cn_0001_c.up.sql",
		"cn_0002_b.up.sql",
		"cn_9999_e.up.sql",
		"cn_10000_h.up.sql",
	)
	got := append([]string(nil), up...)
	sortCNFiles(got, "up")
	for i := range wantUp {
		if got[i] != wantUp[i] {
			t.Fatalf("up sort = %v, want %v", got, wantUp)
		}
	}

	wantDown := make([]string, len(wantUp))
	for i := range wantUp {
		wantDown[i] = wantUp[len(wantUp)-1-i]
	}
	got = append([]string(nil), up...)
	sortCNFiles(got, "down")
	for i := range wantDown {
		if got[i] != wantDown[i] {
			t.Fatalf("down sort = %v, want %v", got, wantDown)
		}
	}
}
