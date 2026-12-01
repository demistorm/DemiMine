package handlers

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
	"time"
)

func cht(t *testing.T, path string, ts time.Time) {
	t.Helper()
	if err := os.Chtimes(path, ts, ts); err != nil {
		t.Fatal(err)
	}
}

func TestLatestModTimeUsesNewestNested(t *testing.T) {
	root := t.TempDir()
	world := filepath.Join(root, "world")
	nested := filepath.Join(world, "region")
	if err := os.MkdirAll(nested, 0755); err != nil {
		t.Fatal(err)
	}
	older := filepath.Join(nested, "r.0.0.mca")
	newest := filepath.Join(nested, "r.0.1.mca")
	for _, p := range []string{older, newest} {
		if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	// set folder times after creating stuff so nothing bumps them
	now := time.Now()
	cht(t, world, now.Add(-3*time.Hour))
	cht(t, nested, now.Add(-2*time.Hour))
	cht(t, older, now.Add(-90*time.Minute))
	cht(t, newest, now.Add(-time.Hour))

	got := latestModTime(world, 0)
	// must be the newest nested file, not the folder's own stale mtime
	// and not just any nested file either — 2s slack for coarse filesystems
	if slack := got.Sub(now.Add(-time.Hour)); slack > 2*time.Second || slack < -2*time.Second {
		t.Errorf("latestModTime(world) = %v, want newest nested file ~%v", got, now.Add(-time.Hour))
	}

	// a plain file just reports itself
	got = latestModTime(older, 0)
	if slack := got.Sub(now.Add(-90 * time.Minute)); slack > 2*time.Second || slack < -2*time.Second {
		t.Errorf("latestModTime(file) = %v, want ~%v", got, now.Add(-90*time.Minute))
	}

	if !latestModTime(filepath.Join(root, "nope"), 0).IsZero() {
		t.Error("missing path should give a zero time")
	}
}

func TestLatestModTimeFollowsLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need extra privileges on windows")
	}
	src := t.TempDir()
	shared := filepath.Join(src, "shared.yml")
	if err := os.WriteFile(shared, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	cht(t, shared, now.Add(-time.Hour))
	cht(t, src, now.Add(-3*time.Hour))

	dst := t.TempDir()
	link := filepath.Join(dst, "linked.yml")
	if err := os.Symlink(shared, link); err != nil {
		t.Fatal(err)
	}
	folderLink := filepath.Join(dst, "linked_dir")
	if err := os.Symlink(src, folderLink); err != nil {
		t.Fatal(err)
	}
	// make the parent look stale so only what's behind the links can be newer
	cht(t, dst, now.Add(-3*time.Hour))

	// the links were made just now, the real file is an hour old
	got := latestModTime(link, 0)
	if slack := got.Sub(now.Add(-time.Hour)); slack > 2*time.Second || slack < -2*time.Second {
		t.Errorf("latestModTime(link) = %v, want the target's mtime ~%v", got, now.Add(-time.Hour))
	}

	// a linked folder (and its parent) also sees through to the real file
	for _, p := range []string{folderLink, dst} {
		got := latestModTime(p, 0)
		if slack := got.Sub(now.Add(-time.Hour)); slack > 2*time.Second || slack < -2*time.Second {
			t.Errorf("latestModTime(%s) = %v, want the target's mtime ~%v", p, got, now.Add(-time.Hour))
		}
	}
}

func TestLatestModTimeSurvivesSymlinkLoop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need extra privileges on windows")
	}
	root := t.TempDir()
	if err := os.Symlink(root, filepath.Join(root, "loop")); err != nil {
		t.Fatal(err)
	}
	// depth cap has to stop this from recursing forever
	latestModTime(root, 0)
}

func TestZipMethodFor(t *testing.T) {
	for _, name := range []string{"a.jar", "b.JAR", "c.mca", "d.log.gz", "e.png"} {
		if got := zipMethodFor(name); got != zip.Store {
			t.Errorf("zipMethodFor(%q) = %d, want Store", name, got)
		}
	}
	for _, name := range []string{"a.yml", "b.log", "c.properties", "d.txt", "noext"} {
		if got := zipMethodFor(name); got != zip.Deflate {
			t.Errorf("zipMethodFor(%q) = %d, want Deflate", name, got)
		}
	}
}

func zipEntries(t *testing.T, body *bytes.Buffer) (files map[string]string, dirs map[string]bool) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(body.Bytes()), int64(body.Len()))
	if err != nil {
		t.Fatalf("zip should be readable: %v", err)
	}
	files = map[string]string{}
	dirs = map[string]bool{}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			dirs[f.Name] = true
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open %s: %v", f.Name, err)
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatalf("read %s: %v", f.Name, err)
		}
		files[f.Name] = string(data)
	}
	return files, dirs
}

func TestServeDirAsZip(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need extra privileges on windows")
	}
	root := t.TempDir()
	world := filepath.Join(root, "world")
	if err := os.MkdirAll(filepath.Join(world, "empty"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(world, "region"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(world, "session.lock"), []byte("lock"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(world, "region", "r.0.0.mca"), []byte("regiondata"), 0644); err != nil {
		t.Fatal(err)
	}
	// linked item inside the folder — should ship as a real copy of the data
	shared := filepath.Join(root, "shared.yml")
	if err := os.WriteFile(shared, []byte("shared: true"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(shared, filepath.Join(world, "linked.yml")); err != nil {
		t.Fatal(err)
	}
	// dangling link should just be skipped
	if err := os.Symlink(filepath.Join(root, "gone"), filepath.Join(world, "dangling")); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	serveDirAsZip(rec, world, "world")

	if got := rec.Header().Get("Content-Type"); got != "application/zip" {
		t.Errorf("Content-Type = %q, want application/zip", got)
	}
	if got := rec.Header().Get("Content-Disposition"); got != "attachment; filename=world.zip" {
		t.Errorf("Content-Disposition = %q", got)
	}

	files, dirs := zipEntries(t, rec.Body)
	want := map[string]string{
		"world/session.lock":     "lock",
		"world/region/r.0.0.mca": "regiondata",
		"world/linked.yml":       "shared: true",
	}
	if len(files) != len(want) {
		names := make([]string, 0, len(files))
		for n := range files {
			names = append(names, n)
		}
		sort.Strings(names)
		t.Errorf("got entries %v, want exactly the %d real files", names, len(want))
	}
	for name, content := range want {
		if files[name] != content {
			t.Errorf("%s = %q, want %q", name, files[name], content)
		}
	}
	// empty folders are kept so the structure survives the round trip
	for _, d := range []string{"world/empty/", "world/region/"} {
		if !dirs[d] {
			t.Errorf("missing dir entry %s", d)
		}
	}

	// names with spaces need a quoted header
	rec = httptest.NewRecorder()
	serveDirAsZip(rec, world, "my world")
	if got := rec.Header().Get("Content-Disposition"); got != `attachment; filename="my world.zip"` {
		t.Errorf("Content-Disposition = %q", got)
	}
}

func TestServeDirAsZipSurvivesSymlinkLoop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need extra privileges on windows")
	}
	root := t.TempDir()
	if err := os.Symlink(root, filepath.Join(root, "loop")); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	serveDirAsZip(rec, root, "loop")
	if _, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len())); err != nil {
		t.Errorf("zip should still be well-formed: %v", err)
	}
}
