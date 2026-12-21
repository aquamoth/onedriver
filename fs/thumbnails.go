package fs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"image"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jstaf/onedriver/fs/graph"
	"github.com/rs/zerolog/log"
)

type thumbnailer struct {
	f           *Filesystem
	mount, root string
	jobs        chan string
	mu          sync.Mutex
	pending     map[string]bool
	offset      int

	ctx      context.Context
	programs map[string]bool // basenames of registered desktop thumbnailers
	onDemand chan struct{}   // bounds previews fetched for thumbnailers
}

type thumbJob struct {
	uri, revision string
	mtime, size   uint64
}

// StartThumbnails opts into server previews before serving the mount.
// The returned function cancels outstanding work and waits for shutdown.
func (f *Filesystem) StartThumbnails(mount string) func() {
	home, err := os.UserCacheDir()
	if err != nil || !filepath.IsAbs(home) || !filepath.IsAbs(mount) {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	t := &thumbnailer{
		f: f, mount: mount, root: filepath.Join(home, "thumbnails"),
		jobs: make(chan string, 128), pending: make(map[string]bool),
		ctx: ctx, programs: thumbnailerPrograms(), onDemand: make(chan struct{}, 2),
	}
	f.thumbs = t
	done := make(chan struct{})
	go func() { defer close(done); t.run(ctx) }()
	return func() { cancel(); <-done }
}

// Never stat the content cache or wait for network I/O on the FUSE path.
// Rotate through large listings so cached entries cannot starve later ones.
func (t *thumbnailer) enqueue(entries []*Inode) {
	if len(entries) == 0 || t.f.IsOffline() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	start := t.offset
	for n := 0; n < len(entries) && len(t.jobs) < cap(t.jobs); n++ {
		i := (start + n) % len(entries)
		t.offset = i + 1
		c := entries[i]
		if !thumbExts[strings.ToLower(filepath.Ext(c.Name()))] || c.IsDir() {
			continue
		}
		id := c.ID()
		if !t.pending[id] && !isLocalID(id) {
			t.pending[id] = true
			t.jobs <- id
		}
	}
}

// Resolve the current parent chain, since parentReference.path may be
// missing or stale after moving an ancestor.
func (t *thumbnailer) snapshot(id string) (thumbJob, bool) {
	var job thumbJob
	c := t.f.GetID(id)
	if c == nil || t.f.hasLocalContent(c) {
		return job, false
	}
	c.RLock()
	d := c.DriveItem
	if d.ID != id || c.hasChanges || d.Parent == nil || d.ModTime == nil || d.Size == 0 || d.File == nil || !thumbExts[strings.ToLower(filepath.Ext(d.Name))] {
		c.RUnlock()
		return job, false
	}
	parent, p := d.Parent.ID, d.Name
	job.size, job.mtime = d.Size, d.ModTimeUnix()
	job.revision = fmt.Sprintf("%x", sha256.Sum256([]byte(id+"\x00"+d.ETag+"\x00"+contentHash(c))))
	c.RUnlock()
	for depth := 0; parent != t.f.root; depth++ {
		if depth >= 256 || parent == "" {
			return job, false
		}
		dir := t.f.GetID(parent)
		if dir == nil {
			return job, false
		}
		p = filepath.Join(dir.Name(), p)
		parent = dir.ParentID()
	}
	job.uri = thumbnailURI(t.mount, p)
	return job, true
}

func (t *thumbnailer) run(ctx context.Context) {
	failed := make(map[thumbJob]time.Time)
	var next time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-t.jobs:
			// A new listing during a fetch may refer to a new revision.
			// Allow one recheck after this job finishes.
			t.mu.Lock()
			delete(t.pending, id)
			t.mu.Unlock()
			if job, ok := t.snapshot(id); ok && time.Now().After(failed[job]) && !t.f.IsOffline() && graph.ThrottledFor() == 0 {
				if !t.process(ctx, id, job, &next) {
					if len(failed) >= 512 {
						failed = make(map[thumbJob]time.Time)
					}
					failed[job] = time.Now().Add(5 * time.Minute)
				}
			}
		}
	}
}

func (t *thumbnailer) process(ctx context.Context, id string, job thumbJob, next *time.Time) bool {
	meta := map[string]string{
		"Thumb::URI":          job.uri,
		"Thumb::MTime":        strconv.FormatUint(job.mtime, 10),
		"Thumb::Size":         strconv.FormatUint(job.size, 10),
		"Software":            "onedriver",
		"onedriver::Revision": job.revision,
	}
	missing := make(map[string]int)
	for _, tier := range thumbTiers {
		p := filepath.Join(t.root, tier.dir, thumbnailName(job.uri))
		if !checkThumbnail(p, meta) {
			missing[p] = tier.size
		}
	}
	if len(missing) == 0 {
		return true
	}
	if delay := time.Until(*next); delay > 0 {
		select {
		case <-ctx.Done():
			return true
		case <-time.After(delay):
		}
	}
	if t.f.IsOffline() || graph.ThrottledFor() > 0 || ctx.Err() != nil {
		return true
	}
	*next = time.Now().Add(500 * time.Millisecond)
	data, err := graph.GetItemThumbnail(ctx, id, t.f.auth)
	if err != nil {
		return false
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width > 1024 || cfg.Height > 1024 || cfg.Width < 1 || cfg.Height < 1 {
		return false
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return false
	}
	for p, size := range missing {
		out, err := encodePNGWithText(scaleToFit(src, size), meta)
		if err != nil {
			return false
		}
		if current, ok := t.snapshot(id); !ok || current != job || ctx.Err() != nil {
			return true
		}
		if !checkThumbnail(p, meta) {
			if err := t.publish(p, out); err != nil {
				log.Warn().Err(err).Msg("Could not cache OneDrive thumbnail")
				return false
			}
		}
	}
	return true
}

// hasLocalContent reports whether an item's full contents are on disk, so a
// local thumbnailer can read them without a download. Any Open leaves a
// cache file behind, even a read-only one that deferred the download, so
// the file existing is not enough.
func (f *Filesystem) hasLocalContent(c *Inode) bool {
	c.RLock()
	id, size, pending := c.DriveItem.ID, int64(c.DriveItem.Size), c.needsDownload
	verified := c.verified.hash != "" && strings.EqualFold(c.verified.hash, contentHash(c))
	c.RUnlock()
	if pending {
		return false
	}
	if verified {
		return true
	}
	st, err := os.Stat(f.content.contentPath(id))
	return err == nil && st.Size() == size && size > 0
}

// thumbnailerPrograms lists the programs registered as freedesktop
// thumbnailers, which GNOME Files runs to make previews from file contents.
func thumbnailerPrograms() map[string]bool {
	dirs := []string{os.Getenv("XDG_DATA_HOME")}
	if dirs[0] == "" {
		if home, err := os.UserHomeDir(); err == nil {
			dirs[0] = filepath.Join(home, ".local/share")
		}
	}
	data := os.Getenv("XDG_DATA_DIRS")
	if data == "" {
		data = "/usr/local/share:/usr/share"
	}
	dirs = append(dirs, filepath.SplitList(data)...)
	programs := make(map[string]bool)
	for _, dir := range dirs {
		files, _ := filepath.Glob(filepath.Join(dir, "thumbnailers", "*.thumbnailer"))
		for _, file := range files {
			content, err := os.ReadFile(file)
			if err != nil {
				continue
			}
			for _, line := range strings.Split(string(content), "\n") {
				if exec, ok := strings.CutPrefix(strings.TrimSpace(line), "Exec="); ok {
					if fields := strings.Fields(exec); len(fields) > 0 {
						programs[filepath.Base(fields[0])] = true
					}
				}
			}
		}
	}
	return programs
}

// isThumbnailer reports whether pid runs a registered thumbnailer. The
// desktop runs them in a sandbox, but FUSE reports the host PID.
func (t *thumbnailer) isThumbnailer(pid uint32) bool {
	if pid == 0 || len(t.programs) == 0 {
		return false
	}
	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return false
	}
	argv0, _, _ := strings.Cut(string(cmdline), "\x00")
	return argv0 != "" && t.programs[filepath.Base(argv0)]
}

// previewInstead serves a desktop thumbnailer that opened a file whose
// contents are not cached. GNOME Files starts thumbnailers before the
// background worker reaches a new folder, and they would download every
// original. Publish the OneDrive preview now; the caller refuses the open,
// and Files then finds the published preview in the cache.
func (t *thumbnailer) previewInstead(id string) {
	select {
	case t.onDemand <- struct{}{}:
		defer func() { <-t.onDemand }()
	case <-t.ctx.Done():
		return
	}
	job, ok := t.snapshot(id)
	if !ok || t.f.IsOffline() || graph.ThrottledFor() > 0 {
		return
	}
	ctx, cancel := context.WithTimeout(t.ctx, 20*time.Second)
	defer cancel()
	var now time.Time
	t.process(ctx, id, job, &now)
}
