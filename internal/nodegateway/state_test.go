package nodegateway

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sandbox-platform/internal/nodeproto"
)

func TestUpgradeCopiesOnlyNodeIdentityAndGate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "node")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "journal.db")
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(testAuthority)
	if err != nil {
		t.Fatal(err)
	}
	id := "journal-" + strings.Repeat("1", 64)
	if _, err := db.Exec(`CREATE TABLE authority(id, value);
		CREATE TABLE journal_identity(id, value);
		CREATE TABLE entrance(id, mode, revision);
		CREATE TABLE commands(payload);
		INSERT INTO commands VALUES ('old-operation-receipt');
		INSERT INTO authority VALUES (1, ?);
		INSERT INTO journal_identity VALUES (1, ?);
		INSERT INTO entrance VALUES (1, 'draining', 5);`, raw, id); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	state := testState(t, dir, testAuthority)
	if state.ID() != id || state.gate() != (nodeproto.Gate{Mode: nodeproto.GateDraining, Revision: 5, Coverage: nodeproto.KnownOnly}) {
		t.Fatal("offline upgrade changed the pinned identity or admission gate")
	}
	saved, err := os.ReadFile(filepath.Join(dir, "node.json"))
	if err != nil || strings.Contains(string(saved), "old-operation-receipt") {
		t.Fatalf("operation state was copied to Node metadata: %v", err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if state = testState(t, dir, testAuthority); state.ID() != id || state.gate().Revision != 5 {
		t.Fatal("reopening Node metadata depends on a legacy database")
	}
}
