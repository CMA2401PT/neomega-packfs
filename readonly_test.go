package packfs

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// 只读查看必须保留文件和临时文件，且快照读取不能打开写入口。
func TestOpenReadOnlyPreservesContainer(t *testing.T) {
	p, name := testPack(t)
	must(t, p.WriteFile("level.dat", []byte("old")))
	must(t, p.Snapshot("before"))
	must(t, p.WriteFile("level.dat", []byte("new")))
	must(t, p.Close())
	before, err := os.ReadFile(name)
	must(t, err)
	stat, err := os.Stat(name)
	must(t, err)
	temporary := name + ".packfs.tmp"
	must(t, os.WriteFile(temporary, []byte("keep"), 0644))
	must(t, os.Chmod(name, 0444))
	read, err := OpenReadOnly(name)
	must(t, err)
	wantFile(t, read, "level.dat", []byte("new"))
	view, err := read.SnapshotFS("before")
	must(t, err)
	wantFile(t, view, "level.dat", []byte("old"))
	must(t, view.Close())
	for _, operation := range []func() error{
		func() error { return read.WriteFile("level.dat", []byte("bad")) },
		read.Commit,
		func() error { return read.Snapshot("bad") },
		func() error { return read.Restore("before") },
		read.Compact,
	} {
		if err := operation(); !errors.Is(err, fs.ErrPermission) {
			t.Fatal(err)
		}
	}
	must(t, read.Close())
	after, err := os.ReadFile(name)
	must(t, err)
	final, err := os.Stat(name)
	must(t, err)
	if !bytes.Equal(before, after) || !stat.ModTime().Equal(final.ModTime()) {
		t.Fatal("只读访问修改了容器")
	}
	kept, err := os.ReadFile(temporary)
	must(t, err)
	if string(kept) != "keep" {
		t.Fatal("临时文件被改动")
	}
}

// 无效输入不能通过只读打开变成新容器。
func TestOpenReadOnlyDoesNotCreate(t *testing.T) {
	name := filepath.Join(t.TempDir(), "missing.pack")
	if _, err := OpenReadOnly(name); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err := os.Stat(name); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	must(t, os.WriteFile(name, nil, 0444))
	if _, err := OpenReadOnly(name); err == nil {
		t.Fatal("空文件被接受")
	}
	if diskSize(t, name) != 0 {
		t.Fatal("空文件被初始化")
	}
}
