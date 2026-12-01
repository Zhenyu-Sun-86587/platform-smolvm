package nodegateway

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"

	"sandbox-platform/internal/nodeproto"
	"sandbox-platform/internal/storage"
)

type migrationTestSource map[string]string

func (s migrationTestSource) OpenMember(_ context.Context, name string) (io.ReadCloser, error) {
	value, found := s[name]
	if !found {
		return nil, storage.ErrMissing
	}
	return io.NopCloser(strings.NewReader(value)), nil
}

func TestMigrationStreamFramesOnlySelectedBytes(t *testing.T) {
	h1 := strings.Repeat("a", 64)
	h2 := strings.Repeat("b", 64)
	m1 := "statepoints/cap-1/objects/" + h1
	m2 := "statepoints/cap-1/objects/" + h2
	root := nodeproto.MigrationRootMember("base")
	manifest := storage.Manifest{Members: map[string]storage.Member{
		storage.WorkerManifestFile: {Bytes: 8, Digest: "sha256:" + h1},
		root:                       {Bytes: 4096, Digest: "sha256:" + h1},
		m1:                         {Bytes: 4, Digest: "sha256:" + h1},
		m2:                         {Bytes: 4, Digest: "sha256:" + h2},
	}}
	members := migrationMembers("operation", []string{"base"}, []string{h1}, manifest)
	source := migrationTestSource{storage.WorkerManifestFile: "manifest", m2: "wire"}
	var wire bytes.Buffer
	if err := writeMigration(context.Background(), &wire, source, members); err != nil {
		t.Fatal(err)
	}
	n := int(binary.BigEndian.Uint32(wire.Next(4)))
	var got []migrationMember
	if err := json.Unmarshal(wire.Next(n), &got); err != nil {
		t.Fatal(err)
	}
	want := []migrationMember{
		{Name: storage.WorkerManifestFile, Member: manifest.Members[storage.WorkerManifestFile]},
		{Name: m1, Member: manifest.Members[m1], PrecopyHash: h1},
		{Name: m2, Member: manifest.Members[m2]},
	}
	if !reflect.DeepEqual(got, want) || wire.String() != "manifestwire" {
		t.Fatalf("unexpected stream: members=%+v payload=%q", got, wire.String())
	}
}

func TestMigrationDiskHoleFrame(t *testing.T) {
	const length = 64 << 10
	original := append(make([]byte, length), []byte("disk tail")...)
	var encoded bytes.Buffer
	n, err := writeSparseMigrationBlock(&encoded, bytes.NewReader(original))
	if err != nil || n != int64(len(original)) || encoded.String() != "\x00\x01disk tail" {
		t.Fatalf("disk frame length=%d payload=%q error=%v", n, encoded.Bytes(), err)
	}
}
