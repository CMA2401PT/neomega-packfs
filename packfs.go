package packfs

import (
	"errors"
	"io/fs"
	"os"
	"sync"
)

const tempFileSuffix = ".packfs.tmp"

// PackFS 把目录树保存在单个容器文件内，通过 Commit 发布工作状态。
// 多个 goroutine 可以共享同一个实例及其文件和快照视图。
type PackFS struct {
	// mu 保护工作树、块存储和句柄生命周期。读操作持共享锁直到数据复制完成。
	mu    sync.RWMutex
	store *blockStore
	file  *os.File
	path  string
	superblock
	committed     superblock
	objects       map[uint64]*object
	files         map[*File]struct{}
	views         map[*View]struct{}
	snapshotIndex map[string]uint32
	fault         error
	closed        bool
	readOnly      bool
}

var (
	_ fs.FS         = (*PackFS)(nil)
	_ fs.ReadDirFS  = (*PackFS)(nil)
	_ fs.StatFS     = (*PackFS)(nil)
	_ fs.ReadFileFS = (*PackFS)(nil)
)

// Open 创建或打开单文件容器，并清理上次压缩留下的固定临时文件。
func Open(path string) (*PackFS, error) {
	if err := os.Remove(path + tempFileSuffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0666)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	p, err := openStore(f, info.Size())
	if err != nil {
		f.Close()
		return nil, err
	}
	p.file = f
	p.path = path
	return p, nil
}

// OpenReadOnly 以操作系统只读句柄打开已有容器，允许读取当前内容及快照。
// 打开和关闭均不创建文件、不清理临时文件、不发布提交。
func OpenReadOnly(path string) (*PackFS, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if info.Size() == 0 {
		f.Close()
		return nil, errors.New("packfs: no valid superblock")
	}
	p, err := openStore(f, info.Size())
	if err != nil {
		f.Close()
		return nil, err
	}
	p.file, p.path, p.readOnly = f, path, true
	return p, nil
}

func openStore(f blockIO, size int64) (*PackFS, error) {
	p := &PackFS{
		store:         newStore(f, size),
		objects:       make(map[uint64]*object),
		files:         make(map[*File]struct{}),
		views:         make(map[*View]struct{}),
		snapshotIndex: make(map[string]uint32),
	}
	p.store.mark(0)
	p.store.mark(1)
	p.store.onWriteError = p.fail
	if size == 0 {
		p.nextID = rootID + 1
		o := &object{id: rootID, parent: rootID, dir: true, linked: true}
		if err := p.saveObject(o); err != nil {
			return nil, err
		}
		if err := p.commit(true); err != nil {
			return nil, err
		}
		return p, nil
	}
	s, ok := loadLatestSuper(f)
	if !ok {
		return nil, errors.New("packfs: no valid superblock")
	}
	p.superblock = s
	p.committed = s
	if err := p.rebuild(); err != nil {
		return nil, err
	}
	if err := p.readSnapshots(); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *PackFS) mutable(op, name string) error {
	if p.fault != nil {
		return p.fault
	}
	if p.closed {
		return pathError(op, name, fs.ErrClosed)
	}
	if p.readOnly {
		return pathError(op, name, fs.ErrPermission)
	}
	return nil
}

func (p *PackFS) fail(err error) error {
	if err != nil && p.fault == nil {
		p.fault = err
	}
	return p.fault
}

// changeError 保留持久化故障的同一个错误值，避免外层路径包装改变它的身份。
func (p *PackFS) changeError(op, name string, err error) error {
	if p.fault != nil {
		return p.fault
	}
	return pathError(op, name, err)
}

// Close 在故障后只关闭底层文件，避免重复发布部分完成的事务。
func (p *PackFS) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return p.fault
	}
	err := p.fault
	if err == nil && !p.readOnly {
		err = p.commit(false)
	}
	p.closed = true
	if p.file != nil {
		if closeErr := p.file.Close(); err == nil {
			err = closeErr
		}
	}
	return err
}
