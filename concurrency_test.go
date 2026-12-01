package packfs

import (
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"sync"
	"testing"
	"time"
)

// readBarrier 让每个读取者停在底层 ReadAt 内，直接观察多个 I/O 调用能否重叠。
type readBarrier struct {
	blockIO
	entered chan struct{}
	release chan struct{}
}

func (b *readBarrier) ReadAt(dst []byte, off int64) (int, error) {
	select {
	case b.entered <- struct{}{}:
		<-b.release
	case <-b.release:
	}
	return b.blockIO.ReadAt(dst, off)
}

func TestParallelReads(t *testing.T) {
	p, _ := testPack(t)
	data := bytes.Repeat([]byte("r"), blockSize)
	must(t, p.WriteFile("region", data))
	must(t, p.Snapshot("old"))
	view, err := p.SnapshotFS("old")
	must(t, err)
	f, err := p.OpenFile("region", os.O_RDONLY)
	must(t, err)
	barrier := &readBarrier{p.store.io, make(chan struct{}), make(chan struct{})}
	p.store.io = barrier

	var readers sync.WaitGroup
	read := func(fn func() ([]byte, error)) {
		readers.Go(func() {
			got, err := fn()
			if err != nil || !bytes.Equal(data, got) {
				t.Errorf("read returned %d bytes, err %v", len(got), err)
			}
		})
	}
	read(func() ([]byte, error) { return p.ReadFile("region") })
	read(func() ([]byte, error) { return view.ReadFile("region") })
	for range 2 {
		read(func() ([]byte, error) {
			buf := make([]byte, len(data))
			n, err := f.ReadAt(buf, 0)
			return buf[:n], err
		})
	}
	defer func() {
		close(barrier.release)
		readers.Wait()
		must(t, f.Close())
		must(t, view.Close())
	}()
	timeout := time.After(5 * time.Second)
	for range 4 {
		select {
		case <-barrier.entered:
		case <-timeout:
			t.Fatal("readers failed to enter block I/O together")
		}
	}
}

func TestConcurrentAppendAndSharedCursor(t *testing.T) {
	p, name := testPack(t)
	const writers, perWriter = 8, 128
	var tasks sync.WaitGroup
	start := make(chan struct{})
	for i := range writers {
		tasks.Go(func() {
			<-start
			f, err := p.OpenFile("log", os.O_CREATE|os.O_WRONLY|os.O_APPEND)
			if err != nil {
				t.Error(err)
				return
			}
			defer func() {
				if err := f.Close(); err != nil {
					t.Error(err)
				}
			}()
			for j := range perWriter {
				var record [4]byte
				binary.LittleEndian.PutUint32(record[:], uint32(i*perWriter+j))
				if n, err := f.Write(record[:]); err != nil || n != len(record) {
					t.Errorf("append: wrote %d bytes, err %v", n, err)
					return
				}
			}
		})
	}
	close(start)
	tasks.Wait()
	must(t, p.Close())
	ro, err := OpenReadOnly(name)
	must(t, err)
	defer func() { must(t, ro.Close()) }()
	f, err := ro.Open("log")
	must(t, err)
	records := make(chan uint32, writers*perWriter)
	for range writers {
		tasks.Go(func() {
			var record [4]byte
			for {
				n, err := f.Read(record[:])
				if n == 0 && err == io.EOF {
					return
				}
				if n != len(record) || err != nil {
					t.Errorf("read record: got %d bytes, err %v", n, err)
					return
				}
				select {
				case records <- binary.LittleEndian.Uint32(record[:]):
				default:
					t.Error("read more records than appended")
					return
				}
			}
		})
	}
	tasks.Wait()
	must(t, f.Close())
	close(records)
	seen := make(map[uint32]bool)
	for id := range records {
		if id >= writers*perWriter || seen[id] {
			t.Fatalf("unexpected record %d", id)
		}
		seen[id] = true
	}
	if len(seen) != writers*perWriter {
		t.Fatalf("read %d distinct records", len(seen))
	}
}

func TestConcurrentReadWriteFile(t *testing.T) {
	p, _ := testPack(t)
	a := bytes.Repeat([]byte("a"), 12*blockSize)
	b := bytes.Repeat([]byte("b"), 10*blockSize)
	must(t, p.WriteFile("region", a))
	must(t, p.Snapshot("old"))
	view, err := p.SnapshotFS("old")
	must(t, err)
	var tasks sync.WaitGroup
	start := make(chan struct{})
	for _, data := range [][]byte{a, b} {
		tasks.Go(func() {
			<-start
			for range 25 {
				if err := p.WriteFile("region", data); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	for range 4 {
		tasks.Go(func() {
			<-start
			for range 25 {
				got, err := p.ReadFile("region")
				if err != nil || (!bytes.Equal(got, a) && !bytes.Equal(got, b)) {
					t.Errorf("incomplete file replacement: %d bytes, err %v", len(got), err)
					return
				}
				got, err = view.ReadFile("region")
				if err != nil || !bytes.Equal(got, a) {
					t.Errorf("changed snapshot: %d bytes, err %v", len(got), err)
					return
				}
			}
		})
	}
	close(start)
	tasks.Wait()
	must(t, view.Close())
}
