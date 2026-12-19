package db

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

// grandfatheredDuplicates are migration numbers that two or more files share.
// They were merged from parallel branches and are applied in name order.
// schema_migrations keys on the file name, so renaming them would re-run them
// on every existing database. No other number may repeat.
var grandfatheredDuplicates = map[string]bool{"026": true, "035": true}

var migrationName = regexp.MustCompile(`^([0-9]{3})_[a-z0-9_]+\.sql$`)

// TestMigrationNumbersUnique: two branches that each add migration N both
// pass on their own and merge into an ambiguous order, so every migration
// file has a three-digit number no other file uses.
func TestMigrationNumbersUnique(t *testing.T) {
	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	byNumber := map[string][]string{}
	for _, e := range entries {
		m := migrationName.FindStringSubmatch(e.Name())
		if m == nil {
			t.Errorf("migration %q is not NNN_lower_snake.sql", e.Name())
			continue
		}
		byNumber[m[1]] = append(byNumber[m[1]], e.Name())
	}
	for n, names := range byNumber {
		if len(names) > 1 && !grandfatheredDuplicates[n] {
			t.Errorf("migration number %s is used by %s; take the next free number", n, strings.Join(names, ", "))
		}
	}
}
