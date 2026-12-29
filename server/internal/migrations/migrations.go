package migrations

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/multica-ai/multica/server/internal/selfexec"
)

const maxSearchDepth = 4

// CN migrations live in a sibling directory so they never share the upstream
// numeric migration sequence. They are applied after every upstream migration
// on the way up and rolled back before upstream migrations on the way down.
const cnMigrationsDirName = "migrations_cn"

var candidateLeaves = []string{
	"migrations",
	filepath.Join("server", "migrations"),
}

// ResolveDir returns the first migrations directory that exists from the
// current working directory.
func ResolveDir() (string, error) {
	seen := make(map[string]bool)
	for _, root := range searchRoots() {
		base := root
		for range maxSearchDepth + 1 {
			for _, leaf := range candidateLeaves {
				dir := filepath.Clean(filepath.Join(base, leaf))
				if seen[dir] {
					continue
				}
				seen[dir] = true
				info, err := os.Stat(dir)
				if err == nil && info.IsDir() {
					return dir, nil
				}
			}
			base = filepath.Join(base, "..")
		}
	}
	return "", fmt.Errorf("migrations directory not found")
}

// ResolveCNDir returns the optional CN migration directory next to the
// upstream migrations directory. CN migrations are intentionally not placed in
// server/migrations because upstream owns that numeric sequence.
func ResolveCNDir() (string, bool, error) {
	dir, err := ResolveDir()
	if err != nil {
		return "", false, err
	}
	cnDir := filepath.Join(filepath.Dir(dir), cnMigrationsDirName)
	info, err := os.Stat(cnDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, err
	}
	if !info.IsDir() {
		return "", false, nil
	}
	return cnDir, true, nil
}

func searchRoots() []string {
	roots := []string{"."}
	if exe, err := selfexec.Resolve(); err == nil {
		roots = append(roots, filepath.Dir(exe))
	}
	return roots
}

// Files returns the migration files for the given direction ("up" or "down")
// in the order they apply. Up runs upstream migrations first and then CN
// migrations; down reverses that so CN changes are rolled back first.
func Files(direction string) ([]string, error) {
	dir, err := ResolveDir()
	if err != nil {
		return nil, err
	}

	suffix := "." + direction + ".sql"
	upstreamFiles, err := filepath.Glob(filepath.Join(dir, "*"+suffix))
	if err != nil {
		return nil, err
	}
	SortFiles(upstreamFiles, direction)

	cnDir, ok, err := ResolveCNDir()
	if err != nil {
		return nil, err
	}
	if !ok {
		return upstreamFiles, nil
	}
	cnFiles, err := filepath.Glob(filepath.Join(cnDir, "*"+suffix))
	if err != nil {
		return nil, err
	}
	sortCNFiles(cnFiles, direction)

	if direction == "down" {
		return append(cnFiles, upstreamFiles...), nil
	}
	return append(upstreamFiles, cnFiles...), nil
}

// SortFiles puts migration files in apply order: by numeric prefix, then by
// name for the historical files that share a prefix, and reversed for "down".
//
// Sorting the names as strings put every three-digit file in numeric order
// only because they all have the same width: "1000_x" sorts before "100_x",
// so a fresh database would apply migration 1000 before most of the tables it
// changes exist. Files without a numeric prefix go last.
func SortFiles(files []string, direction string) {
	sort.SliceStable(files, func(i, j int) bool {
		if direction == "down" {
			return migrationFileLess(files[j], files[i])
		}
		return migrationFileLess(files[i], files[j])
	})
}

func migrationFileLess(a, b string) bool {
	aBase, bBase := filepath.Base(a), filepath.Base(b)
	aNumber, aOK := numericPrefix(aBase)
	bNumber, bOK := numericPrefix(bBase)
	switch {
	case aOK && bOK && aNumber != bNumber:
		return aNumber < bNumber
	case aOK != bOK:
		return aOK
	}
	return aBase < bBase
}

func numericPrefix(base string) (int, bool) {
	prefix, _, ok := strings.Cut(base, "_")
	if !ok {
		return 0, false
	}
	number, err := strconv.Atoi(prefix)
	return number, err == nil
}

func sortCNFiles(files []string, direction string) {
	sort.SliceStable(files, func(i, j int) bool {
		if direction == "down" {
			return cnMigrationFileLess(files[j], files[i])
		}
		return cnMigrationFileLess(files[i], files[j])
	})
}

func cnMigrationFileLess(a, b string) bool {
	aBase, bBase := filepath.Base(a), filepath.Base(b)
	aNumber, aOK := cnNumericPrefix(aBase)
	bNumber, bOK := cnNumericPrefix(bBase)
	switch {
	case aOK && bOK && aNumber != bNumber:
		return aNumber < bNumber
	case aOK != bOK:
		return aOK
	}
	return aBase < bBase
}

// cnNumericPrefix parses names such as cn_0001_runtime_profile...; CN
// versions keep their cn_ prefix in schema_migrations, so they can never
// collide with an upstream version string even if their numbers overlap.
func cnNumericPrefix(base string) (int, bool) {
	rest, ok := strings.CutPrefix(base, "cn_")
	if !ok {
		return 0, false
	}
	prefix, _, ok := strings.Cut(rest, "_")
	if !ok {
		return 0, false
	}
	number, err := strconv.Atoi(prefix)
	return number, err == nil
}

// AllVersions returns every "up" migration version found on disk, in apply
// order. The readiness check verifies that all of them are recorded in
// schema_migrations — checking only the lexically-last version would miss an
// out-of-order migration (one numbered below an already-applied later one),
// letting a server report ready while running against a schema that lacks it.
func AllVersions() ([]string, error) {
	files, err := Files("up")
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no up migrations found")
	}
	versions := make([]string, len(files))
	for i, f := range files {
		versions[i] = ExtractVersion(f)
	}
	return versions, nil
}

// ExtractVersion strips the .up.sql / .down.sql suffix from a migration file.
func ExtractVersion(filename string) string {
	base := filepath.Base(filename)
	base = strings.TrimSuffix(base, ".up.sql")
	base = strings.TrimSuffix(base, ".down.sql")
	return base
}
