package fs

import (
	"encoding/json"
	"strings"

	"github.com/jstaf/onedriver/fs/graph"
	"github.com/rs/zerolog/log"
	bolt "go.etcd.io/bbolt"
)

// restoreListing keeps the fresh root's identity and attributes. Linking it
// to the saved children lets GetID load the rest of the tree lazily. Never
// seed a potentially stale tree if Graph cannot confirm the checkpoint.
func (f *Filesystem) restoreListing(root *Inode) {
	var saved *Inode
	var cursor string
	err := f.db.View(func(tx *bolt.Tx) error {
		cursor = string(tx.Bucket(bucketDelta).Get([]byte("deltaLink")))
		if cursor == "" {
			return nil
		}
		var err error
		saved, err = NewInodeJSON(tx.Bucket(bucketMetadata).Get([]byte("root")))
		return err
	})
	if err != nil || saved == nil || saved.ID() != root.ID() || saved.children == nil {
		return
	}
	body, err := graph.Get(cursor, f.auth)
	if err != nil {
		return
	}
	var page deltaResponse
	if json.Unmarshal(body, &page) != nil || page.Values == nil || len(page.Values) != 0 || page.NextLink != "" {
		return
	}
	next := strings.TrimPrefix(page.DeltaLink, graph.GraphURL)
	if !strings.HasPrefix(next, "/") {
		return
	}
	root.children, root.subdir = saved.children, saved.subdir
	f.deltaLink = next
	log.Info().Msg("Restored unchanged directory index.")
}
