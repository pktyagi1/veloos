// Tests for the audit recorder, using an in-memory buffer instead of a file.
package audit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// failingWriter simulates a full disk: every write fails.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

type shortWriter struct{}

func (shortWriter) Write([]byte) (int, error) { return 0, nil }

// TestRecordsAndWriteErrors checks the JSON-lines format and that write errors
// are reported instead of being silently ignored.
func TestRecordsAndWriteErrors(t *testing.T) {
	var output bytes.Buffer
	if err := New(&output).Write("admin", "container.start", "demo", "intent"); err != nil {
		t.Fatal(err)
	}
	var record Record
	if err := json.Unmarshal(output.Bytes(), &record); err != nil {
		t.Fatal(err)
	}
	if record.Actor != "admin" || record.Target != "demo" || record.Timestamp.IsZero() {
		t.Fatalf("record=%+v", record)
	}
	if err := New(failingWriter{}).Write("admin", "container.stop", "demo", "success"); err == nil {
		t.Fatal("audit failure hidden")
	}
	if err := New(shortWriter{}).Write("admin", "container.stop", "demo", "success"); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write error=%v", err)
	}
}

func TestFileRotationRetainsNewestRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	recorder, err := OpenFile(path, 1, 3)
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 8; index++ {
		if err := recorder.Write("admin", "test.action", fmt.Sprintf("record-%d", index), "success"); err != nil {
			t.Fatal(err)
		}
	}
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}

	var got []string
	for index := 2; index >= 0; index-- {
		name := path
		if index > 0 {
			name = fmt.Sprintf("%s.%d", path, index)
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read retained file %s: %v", name, err)
		}
		info, err := os.Stat(name)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("audit file permissions %s: info=%v err=%v", name, info, err)
		}
		var record Record
		if err := json.Unmarshal(bytes.TrimSpace(data), &record); err != nil {
			t.Fatalf("invalid JSON Lines record in %s: %v", name, err)
		}
		got = append(got, record.Target)
	}
	if fmt.Sprint(got) != "[record-5 record-6 record-7]" {
		t.Fatalf("retained records=%v", got)
	}
	if _, err := os.Lstat(path + ".3"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("older archive was retained: %v", err)
	}

	recorder, err = OpenFile(path, 1, 3)
	if err != nil {
		t.Fatal(err)
	}
	if err := recorder.Write("admin", "test.action", "record-8", "success"); err != nil {
		t.Fatal(err)
	}
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestOpenFileRejectsUnsafeFiles(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "target")
	if err := os.WriteFile(target, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(directory, "audit.jsonl")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFile(link, 1024, 3); err == nil {
		t.Fatal("accepted audit-file symlink")
	}

	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(link, []byte("not private"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFile(link, 1024, 3); err == nil {
		t.Fatal("accepted a group-readable audit file")
	}
}

func TestRotationRejectsUnsafeArchiveAndKeepsActiveFile(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "audit.jsonl")
	recorder, err := OpenFile(path, 1, 3)
	if err != nil {
		t.Fatal(err)
	}
	if err := recorder.Write("admin", "test.action", "record-1", "success"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(directory, "elsewhere"), path+".1"); err != nil {
		t.Fatal(err)
	}
	if err := recorder.Write("admin", "test.action", "record-2", "success"); err == nil {
		t.Fatal("rotation accepted a symlink archive")
	}
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(data, []byte("record-1")) {
		t.Fatalf("active audit record lost after failed rotation: %q, %v", data, err)
	}
}
