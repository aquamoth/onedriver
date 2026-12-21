package e2e

import (
	"bytes"
	"crypto/md5"
	"fmt"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/jstaf/onedriver/fs"
	"github.com/jstaf/onedriver/fs/graph"
)

func thumbnailFixture(t *testing.T) *fakeGraph {
	t.Helper()
	g := newFakeGraph()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 512, 256))); err != nil {
		t.Fatal(err)
	}
	g.thumbnail = buf.Bytes()
	return g
}

func TestServerThumbnails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", home)
	g := thumbnailFixture(t)
	const name = "旅行 #%;.JPG"
	g.add(name, []byte("original"))
	g.add("plain.txt", []byte("text"))
	token := router.register(g)
	defer router.unregister(token)
	f := fs.NewFilesystem(&graph.Auth{AccessToken: token, ExpiresAt: time.Now().Add(time.Hour).Unix()}, t.TempDir())
	list := func() {
		in := &fuse.OpenIn{}
		in.NodeId = 1
		out := &fuse.OpenOut{}
		if status := f.OpenDir(nil, in, out); status != fuse.OK {
			t.Fatal(status)
		}
		f.ReleaseDir(&fuse.ReleaseIn{Fh: out.Fh})
	}
	endpoint := graph.IDPath(idOf(name)) + "/thumbnails/0/c512x512/content"
	list()
	if g.requestCount(endpoint) != 0 {
		t.Fatal("enabled by default")
	}
	stop := f.StartThumbnails("/mnt/My Drive")
	defer stop()
	for i := 0; i < 10; i++ {
		list()
	}
	const uri = "file:///mnt/My%20Drive/%E6%97%85%E8%A1%8C%20%23%25%3B.JPG"
	file := fmt.Sprintf("%x.png", md5.Sum([]byte(uri)))
	for tier, size := range map[string]int{"normal": 128, "large": 256, "x-large": 512} {
		p := filepath.Join(home, "thumbnails", tier, file)
		eventually(t, 3*time.Second, "missing "+p, func() bool { _, err := os.Stat(p); return err == nil })
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil || img.Bounds() != image.Rect(0, 0, size, size/2) {
			t.Fatalf("invalid %s PNG: %v", tier, err)
		}
		for _, s := range []string{"Thumb::URI\x00" + uri, fmt.Sprintf("Thumb::MTime\x00%d", g.modTime.Unix()), "Thumb::Size\x008"} {
			if !bytes.Contains(data, []byte(s)) {
				t.Fatalf("missing %q", s)
			}
		}
		info, _ := os.Stat(p)
		if info.Mode().Perm() != 0600 {
			t.Fatal(info.Mode())
		}
	}
	list()
	// A second job acts as a barrier after the repeated listing.
	c := f.GetID(idOf("plain.txt"))
	c.SetName("other.pdf")
	list()
	eventually(t, 3*time.Second, "barrier", func() bool { return g.requestCount(graph.IDPath(c.ID())+"/thumbnails/0/c512x512/content") == 1 })
	if g.requestCount(endpoint) != 1 {
		t.Fatal("repeated thumbnail fetch")
	}
	original := f.GetID(idOf(name))
	original.Lock()
	original.ETag = "changed-with-same-size-and-time"
	original.Unlock()
	list()
	eventually(t, 3*time.Second, "revision refresh", func() bool { return g.requestCount(endpoint) == 2 })
	if g.requestCount(graph.IDPath(idOf(name))+"/content") != 0 {
		t.Fatal("downloaded original")
	}
}

func TestGIOThumbnailLookup(t *testing.T) {
	if _, err := exec.LookPath("gio"); err != nil {
		t.Skip("gio unavailable")
	}
	home := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", home)
	g := thumbnailFixture(t)
	const name = "Pictures/å #%;.jpg"
	g.add(name, []byte("original"))
	m := mount(t, g, options{thumbnails: true})
	if _, err := os.ReadDir(filepath.Join(m.dir, "Pictures")); err != nil {
		t.Fatal(err)
	}
	eventually(t, 3*time.Second, "thumbnail", func() bool {
		files, _ := os.ReadDir(filepath.Join(home, "thumbnails", "normal"))
		return len(files) == 1 && filepath.Ext(files[0].Name()) == ".png"
	})
	cmd := exec.Command("gio", "info", "-a", "thumbnail::*", filepath.Join(m.dir, name))
	cmd.Env = append(os.Environ(), "LC_ALL=C", "GIO_USE_VFS=local")
	out, err := cmd.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("thumbnail::is-valid: TRUE")) {
		t.Fatalf("gio: %v %s", err, out)
	}
	if g.requestCount(graph.IDPath(idOf(name))+"/content") != 0 {
		t.Fatal("downloaded original")
	}
}

func TestMissingThumbnailDoesNotFetchOriginal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", home)
	g := newFakeGraph()
	g.add("a.jpg", []byte("original"))
	g.add("b.jpg", []byte("original"))
	m := mount(t, g, options{thumbnails: true})
	list := func() {
		if _, err := os.ReadDir(m.dir); err != nil {
			t.Fatal(err)
		}
	}
	list()
	const suffix = "/thumbnails/0/c512x512/content"
	a, b := graph.IDPath(idOf("a.jpg")), graph.IDPath(idOf("b.jpg"))
	eventually(t, 3*time.Second, "second 404", func() bool { return g.requestCount(b+suffix) == 1 })
	g.set(func(g *fakeGraph) { g.thumbnail = []byte("invalid image") })
	c := m.fs.GetID(idOf("b.jpg"))
	c.Lock()
	c.ETag = "new"
	c.Unlock()
	list()
	eventually(t, 3*time.Second, "retry after revision change", func() bool { return g.requestCount(b+suffix) == 2 })
	if g.requestCount(a+suffix) != 1 || g.requestCount(a+"/content")+g.requestCount(b+"/content") != 0 {
		t.Fatal("retried missing preview or downloaded an original")
	}
}

// GNOME Files runs a thumbnailer for any file without a cached preview, often
// before the background worker gets to it. That must not download originals.
func TestThumbnailerGetsServerPreview(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", home)
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_DATA_DIRS", data)
	os.Mkdir(filepath.Join(data, "thumbnailers"), 0755)
	entry := "[Thumbnailer Entry]\nExec=/usr/bin/fake-thumbnailer -s %s %u %o\nMimeType=image/jpeg;\n"
	if err := os.WriteFile(filepath.Join(data, "thumbnailers", "fake.thumbnailer"), []byte(entry), 0644); err != nil {
		t.Fatal(err)
	}
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Skip("cat unavailable")
	}
	g := thumbnailFixture(t)
	g.add("photo.jpg", []byte("original"))
	g.add("other.jpg", []byte("other original"))
	g.add("sniffed.jpg", []byte("sniffed original"))
	m := mount(t, g, options{thumbnails: true})
	read := func(argv0, name string) error {
		cmd := &exec.Cmd{Path: cat, Args: []string{argv0, filepath.Join(m.dir, name)}}
		return cmd.Run()
	}

	// No directory listing, so only the thumbnailer's open can fetch this.
	if err := read("fake-thumbnailer", "photo.jpg"); err == nil {
		t.Fatal("thumbnailer could read an uncached original")
	}
	uri := "file://" + filepath.ToSlash(filepath.Join(m.dir, "photo.jpg"))
	p := filepath.Join(home, "thumbnails", "large", fmt.Sprintf("%x.png", md5.Sum([]byte(uri))))
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("preview not published before the open returned: %v", err)
	}
	const suffix = "/thumbnails/0/c512x512/content"
	if g.requestCount(graph.IDPath(idOf("photo.jpg"))+suffix) != 1 {
		t.Fatal("expected one thumbnail request")
	}
	if g.requestCount(graph.IDPath(idOf("photo.jpg"))+"/content") != 0 {
		t.Fatal("thumbnailer downloaded the original")
	}

	// Files opens every file itself to sniff its type before thumbnailing.
	// That leaves a cache file without the contents behind.
	f, err := os.Open(filepath.Join(m.dir, "sniffed.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := read("fake-thumbnailer", "sniffed.jpg"); err == nil {
		t.Fatal("thumbnailer could read a file another program had opened")
	}
	if g.requestCount(graph.IDPath(idOf("sniffed.jpg"))+suffix) != 1 {
		t.Fatal("no preview fetched for a file another program had opened")
	}
	if g.requestCount(graph.IDPath(idOf("sniffed.jpg"))+"/content") != 0 {
		t.Fatal("thumbnailer downloaded an original another program had opened")
	}

	// Other programs still read files, and cached contents stay readable
	// by thumbnailers since reading them costs no download.
	if err := read("cat", "other.jpg"); err != nil {
		t.Fatalf("ordinary read failed: %v", err)
	}
	if err := read("fake-thumbnailer", "other.jpg"); err != nil {
		t.Fatalf("thumbnailer could not read cached contents: %v", err)
	}
	if g.requestCount(graph.IDPath(idOf("other.jpg"))+suffix) != 0 {
		t.Fatal("fetched a preview for cached contents")
	}
}
