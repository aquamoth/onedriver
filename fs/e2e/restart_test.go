package e2e

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/jstaf/onedriver/fs"
	"github.com/jstaf/onedriver/fs/graph"
	bolt "go.etcd.io/bbolt"
)

// Seed the on-disk records written by SerializeAll without starting a
// long-lived poller or requiring a second process to release its DB lock.
func TestRestartIndex(t *testing.T) {
	for _, tc := range []struct {
		name         string
		savedID      string
		changed      bool
		wantListings int
	}{
		{"unchanged", rootID, false, 0},
		{"remote change", rootID, true, 1},
		{"different drive", "another-root", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newFakeGraph()
			g.add("docs/report.txt", []byte("original"))
			dir := t.TempDir()
			db, err := bolt.Open(filepath.Join(dir, "onedriver.db"), 0600, nil)
			if err != nil {
				t.Fatal(err)
			}
			err = db.Update(func(tx *bolt.Tx) error {
				meta, err := tx.CreateBucket([]byte("metadata"))
				if err != nil {
					return err
				}
				delta, err := tx.CreateBucket([]byte("delta"))
				if err != nil {
					return err
				}
				if err := delta.Put([]byte("deltaLink"), []byte("/me/drive/root/delta?token=saved")); err != nil {
					return err
				}
				for _, path := range []string{"", trashName(), "docs", "docs/report.txt"} {
					node := fs.SerializeableInode{DriveItem: g.item(path)}
					key := node.ID
					if path == "" {
						node.ID = tc.savedID
						key = "root"
					}
					if path == "" || path == "docs" {
						for _, child := range g.children(path) {
							node.Children = append(node.Children, child.ID)
						}
					}
					b, err := json.Marshal(node)
					if err != nil {
						return err
					}
					if err := meta.Put([]byte(key), b); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if tc.changed {
				g.add("docs/new.txt", []byte("new"))
				g.deltas = []graph.DriveItem{g.item("docs/new.txt")}
			}
			token := router.register(g)
			defer router.unregister(token)
			auth := &graph.Auth{AccessToken: token, ExpiresAt: time.Now().Add(time.Hour).Unix()}
			filesystem := fs.NewFilesystem(auth, dir)
			files, err := filesystem.GetChildrenPath("/docs", auth)
			if err != nil {
				t.Fatal(err)
			}
			if files["REPORT.TXT"] == nil || (files["NEW.TXT"] != nil) != tc.changed {
				t.Fatalf("incorrect restored directory %v", files)
			}
			for _, id := range []string{rootID, idOf("docs")} {
				if n := g.requestCount("/me/drive/items/" + id + "/children"); n != tc.wantListings {
					t.Errorf("%s listings = %d, want %d", id, n, tc.wantListings)
				}
			}
		})
	}
}
