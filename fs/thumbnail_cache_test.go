package fs

import (
	"fmt"
	"image"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jstaf/onedriver/fs/graph"

	bolt "go.etcd.io/bbolt"
)

// Run without the live-account TestMain using only non-test fs sources
// and this file.
func TestThumbnailEviction(t *testing.T) {
	root := t.TempDir()
	db, err := bolt.Open(filepath.Join(root, "test.db"), 0600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.NoSync = true
	worker := thumbnailer{f: &Filesystem{db: db}, root: root}
	path := func(i int) string { return filepath.Join(root, "normal", fmt.Sprintf("%d.png", i)) }
	for i := 0; i < maxThumbnailFiles+2; i++ {
		if err := worker.publish(path(i), []byte("ours")); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			if err := os.WriteFile(path(1), []byte("replacement"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := os.Stat(path(0)); !os.IsNotExist(err) {
		t.Fatal("oldest entry not evicted")
	}
	if data, err := os.ReadFile(path(1)); err != nil || string(data) != "replacement" {
		t.Fatal("evicted another producer's entry")
	}
	if err := worker.publish(path(2), make([]byte, maxPNG+1)); err == nil {
		t.Fatal("accepted oversized thumbnail")
	}
}

func TestThumbnailInvalidation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "thumb.png")
	meta := map[string]string{"Software": "onedriver", "Thumb::URI": "file:///tmp/test", "Thumb::MTime": "1", "Thumb::Size": "10", "onedriver::Revision": "a"}
	for _, key := range []string{"Thumb::MTime", "Thumb::Size", "onedriver::Revision"} {
		data, err := encodePNGWithText(image.NewRGBA(image.Rect(0, 0, 1, 1)), meta)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeFileAtomic(p, data); err != nil {
			t.Fatal(err)
		}
		if !checkThumbnail(p, meta) {
			t.Fatal("fresh thumbnail rejected")
		}
		meta[key] += "2"
		if checkThumbnail(p, meta) {
			t.Fatalf("ignored %s", key)
		}
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("stale thumbnail after %s change", key)
		}
	}
}

func TestThumbnailQueue(t *testing.T) {
	f := &Filesystem{auth: &graph.Auth{}, content: NewLoopbackCache(t.TempDir()), root: "root"}
	worker := thumbnailer{f: f, jobs: make(chan string, 2), pending: make(map[string]bool)}
	entries := make([]*Inode, 0, 4)
	now := time.Now()
	for _, id := range []string{"local-new", "a", "b", "c"} {
		c := &Inode{DriveItem: graph.DriveItem{
			ID: id, Name: id + ".jpg", Parent: &graph.DriveItemParent{ID: "root"}, File: &graph.File{}, ModTime: &now, Size: 1,
		}}
		entries = append(entries, c)
		f.metadata.Store(id, c)
	}
	f.offline = true
	worker.enqueue(entries)
	if len(worker.jobs) != 0 {
		t.Fatal("queued while offline")
	}
	f.offline = false
	worker.enqueue(entries[:2])
	worker.enqueue(entries)
	if len(worker.jobs) != 2 || <-worker.jobs != "a" || <-worker.jobs != "b" {
		t.Fatal("queue did not skip local or duplicate entries")
	}
	worker.enqueue(entries)
	if len(worker.jobs) != 1 || <-worker.jobs != "c" {
		t.Fatal("did not resume at the next file")
	}
	if err := f.content.Insert("a", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, ok := worker.snapshot("a"); ok {
		t.Fatal("scheduled cached original")
	}
	entries[2].hasChanges = true
	if _, ok := worker.snapshot("b"); ok {
		t.Fatal("scheduled uncommitted changes")
	}
	before, ok := worker.snapshot("c")
	if !ok {
		t.Fatal("missing eligible file")
	}
	entries[3].SetName("renamed.jpg")
	after, ok := worker.snapshot("c")
	if !ok || before.uri == after.uri {
		t.Fatal("rename did not invalidate path")
	}
}
