package deployops

import (
	"database/sql"
	"os"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

func TestHealthFailureRestoresStoppedRelease(t *testing.T) {
	dir := t.TempDir()
	e := engine{ctx: t.Context(), stage: dir + "/stage", o: Options{Install: dir + "/install"}, active: []string{"deepfork-node.service"}, servicesStopped: true}
	for _, p := range []string{e.stage + "/old/" + composioInstall, e.o.Install + "/" + composioInstall} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	put := func(path, value string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), mode); err != nil {
			t.Fatal(err)
		}
	}
	put(dir+"/systemctl", "#!/bin/sh\ncase \"$1\" in is-active) exit 1;; esac\n", 0755)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	e.installed = []string{"platformd", composioInstall}
	e.moved = []string{"platformd", composioInstall}
	put(e.stage+"/old/platformd", "binary A", 0755)
	put(e.o.Install+"/platformd", "binary B", 0755)
	put(e.stage+"/old/"+composioInstall+"/worker.mjs", "worker A", 0644)
	put(e.o.Install+"/"+composioInstall+"/worker.mjs", "worker B", 0644)
	cfg := dir + "/platform.yaml"
	put(cfg, "config B", 0640)
	put(e.stage+"/old/platform.yaml", "config A", 0600)
	e.configBackups = map[string]string{cfg: e.stage + "/old/platform.yaml"}
	for _, name := range []string{"platform.db", "catalog.sqlite"} {
		path := dir + "/" + name
		db, err := sql.Open("sqlite3", path+"?_journal_mode=WAL")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(`CREATE TABLE pins(digest TEXT); INSERT INTO pins VALUES('A')`); err != nil {
			t.Fatal(err)
		}
		if err = e.backupDatabase(path, name); err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(`UPDATE pins SET digest='B'`); err != nil {
			t.Fatal(err)
		}
		db.Close()
	}
	if err := e.verifyUpgrade(); err == nil {
		t.Fatal("injected health check passed")
	}
	if err := e.restoreUpgrade(); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{cfg: "config A", e.o.Install + "/platformd": "binary A", e.o.Install + "/" + composioInstall + "/worker.mjs": "worker A"} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatal(path, string(got), err)
		}
	}
	for _, b := range e.databases {
		db, err := sql.Open("sqlite3", b.path)
		if err != nil {
			t.Fatal(err)
		}
		var got string
		err = db.QueryRow("SELECT digest FROM pins").Scan(&got)
		db.Close()
		if err != nil || got != "A" {
			t.Fatal(got, err)
		}
	}
}

func TestRenewOnlySelectedControllerPins(t *testing.T) {
	raw := []byte(`{"nodes":[{"worker_id":"first","journal_id":"retain","routes":[{"manifest":"path","bundle_digest":"A","state_reader_id":"old"}]},{"worker_id":"second","routes":[{"manifest":"path","bundle_digest":"C","state_reader_id":"other"}]}]}`)
	a, b := releaseIdentity{Digest: "A"}, releaseIdentity{Digest: "B"}
	a.Contracts.Reader, b.Contracts.Reader = "old", "new"
	data, err := refreshPins(raw, "path", a, b, "first")
	if err != nil || !strings.Contains(string(data), `"bundle_digest": "B"`) || !strings.Contains(string(data), `"bundle_digest": "C"`) || !strings.Contains(string(data), `"journal_id": "retain"`) {
		t.Fatal(string(data), err)
	}
}

func TestUpgradeKeepsIdenticalRuntime(t *testing.T) {
	dir := t.TempDir()
	e := engine{ctx: t.Context(), stage: dir + "/stage", o: Options{Install: dir + "/installed"},
		active: []string{"deepfork-platformd.service", "deepfork-resourced.service", "deepfork-serve.service"}}
	for _, root := range []string{e.o.Install + "/runtime", e.stage + "/new/runtime"} {
		if err := os.MkdirAll(root, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(root+"/runtime-bundle.json", []byte(`{"bundle_digest":"same","contracts":{"state_reader_id":"reader"}}`), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(root+"/worker", []byte("release"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.prepareBundleUpgrade(); err != nil {
		t.Fatal(err)
	}
	if units := e.changingServices(); !e.keepRuntime || len(units) != 1 || units[0] != "deepfork-platformd.service" {
		t.Fatalf("would restart %v", units)
	}
	if err := os.WriteFile(e.o.Install+"/runtime/worker", []byte("different"), 0755); err != nil {
		t.Fatal(err)
	}
	e.keepRuntime = false
	if err := e.prepareBundleUpgrade(); err == nil || e.keepRuntime {
		t.Fatal("accepted mismatched runtime bytes")
	}
}
