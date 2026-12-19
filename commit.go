package packfs

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
)

const (
	formatVersion uint32 = 1

	superVersionOffset    = 8
	superGenerationOffset = 12
	superRootOffset       = 20
	superSnapshotsOffset  = 24
	superNextIDOffset     = 28
	superCRCOffset        = 36
	superHeaderSize       = 40
	superSlotCount        = 2

	garbageScanDivisor = 4
)

var superMagic = [8]byte{'P', 'A', 'C', 'K', 'F', 'S', 0, 0}

// superblock 是版本发布点；CRC 覆盖校验字段置零后的完整字段区。
type superblock struct {
	generation uint64
	root       uint32
	snapshots  uint32
	nextID     uint64
}

func (s superblock) encode() []byte {
	b := make([]byte, blockSize)
	copy(b, superMagic[:])
	put32(b, superVersionOffset, formatVersion)
	binary.LittleEndian.PutUint64(b[superGenerationOffset:superRootOffset], s.generation)
	put32(b, superRootOffset, s.root)
	put32(b, superSnapshotsOffset, s.snapshots)
	binary.LittleEndian.PutUint64(b[superNextIDOffset:superCRCOffset], s.nextID)
	put32(b, superCRCOffset, crc32.ChecksumIEEE(b[:superHeaderSize]))
	return b
}

func decodeSuper(b []byte) (superblock, bool) {
	if !bytes.Equal(b[:len(superMagic)], superMagic[:]) || get32(b, superVersionOffset) != formatVersion {
		return superblock{}, false
	}
	want := get32(b, superCRCOffset)
	put32(b, superCRCOffset, 0)
	if crc32.ChecksumIEEE(b[:superHeaderSize]) != want {
		return superblock{}, false
	}
	return superblock{
		generation: binary.LittleEndian.Uint64(b[superGenerationOffset:superRootOffset]),
		root:       get32(b, superRootOffset),
		snapshots:  get32(b, superSnapshotsOffset),
		nextID:     binary.LittleEndian.Uint64(b[superNextIDOffset:superCRCOffset]),
	}, true
}

func loadLatestSuper(f blockIO) (superblock, bool) {
	var best superblock
	found := false
	for i := 0; i < superSlotCount; i++ {
		b := make([]byte, blockSize)
		if _, err := f.ReadAt(b, int64(i)*blockSize); err != nil {
			continue
		}
		s, ok := decodeSuper(b)
		if ok && (!found || s.generation > best.generation) {
			best = s
			found = true
		}
	}
	return best, found
}

// Commit 先同步块，再同步发布新根的超级块，最后才释放旧版本独占的空间。
func (p *PackFS) Commit() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.commit(false)
}

// commit 把全量回收留给显式版本切换，普通提交只处理本事务撤下的块。
func (p *PackFS) commit(fullScan bool) error {
	if err := p.mutable("commit", p.path); err != nil {
		return err
	}
	s := p.store
	modified := len(s.dirty) != 0 || len(s.owned) != 0 || p.superblock != p.committed
	if !modified && !fullScan && len(s.freed) == 0 {
		return nil
	}
	if modified {
		if err := s.flush(); err != nil {
			return err
		}
		if err := s.io.Sync(); err != nil {
			return p.fail(err)
		}
		next := p.superblock
		next.generation++
		if err := writeFullAt(s.io, next.encode(), int64(next.generation%superSlotCount)*blockSize); err != nil {
			return p.fail(err)
		}
		if err := s.io.Sync(); err != nil {
			return p.fail(err)
		}
		p.superblock = next
		p.committed = next
		s.owned = make(map[uint32]struct{})
	}
	if !fullScan {
		s.reclaim()
		fullScan = s.oldGarbage > s.usedCount/garbageScanDivisor
	}
	if fullScan {
		if err := p.rebuild(); err != nil {
			return p.fail(err)
		}
	}
	return p.trim()
}

// trim 只在实际存在空闲尾部时截断，避免每次小提交都调用 Truncate。
func (p *PackFS) trim() error {
	size := int64(p.store.end) * blockSize
	if size < p.store.diskSize {
		if err := p.store.io.Truncate(size); err != nil {
			return p.fail(err)
		}
		p.store.diskSize = size
	}
	return nil
}

// blockScanner 只读取树页和映射页，数据块仅标记地址；共享页只扫描一次。
type blockScanner struct {
	s      *blockStore
	seen   map[uint32]bool
	bitmap []uint64
	end    uint64
	count  uint64
}

func (v *blockScanner) mark(id uint32) {
	for int(id/bitmapWordBits) >= len(v.bitmap) {
		v.bitmap = append(v.bitmap, 0)
	}
	mask := uint64(1) << (id % bitmapWordBits)
	if v.bitmap[id/bitmapWordBits]&mask == 0 {
		v.bitmap[id/bitmapWordBits] |= mask
		v.count++
	}
	if uint64(id) >= v.end {
		v.end = uint64(id) + 1
	}
}

func (v *blockScanner) enter(id uint32) bool {
	if id == 0 || v.seen[id] {
		return false
	}
	v.seen[id] = true
	v.mark(id)
	return true
}

func (v *blockScanner) content(o *object) error {
	if o.size <= maxInlineSize {
		return nil
	}
	if o.size <= maxDirectSize {
		for _, id := range o.direct {
			if id != 0 {
				v.mark(id)
			}
		}
		return nil
	}
	if !v.enter(o.indirect) {
		return nil
	}
	firstMap, err := v.s.read(o.indirect)
	if err != nil {
		return err
	}
	for i := 0; i < mapEntryCount; i++ {
		id := get32(firstMap, i*4)
		if !v.enter(id) {
			continue
		}
		secondMap, err := v.s.read(id)
		if err != nil {
			return err
		}
		for j := 0; j < mapEntryCount; j++ {
			if data := get32(secondMap, j*4); data != 0 {
				v.mark(data)
			}
		}
	}
	return nil
}

func (v *blockScanner) tree(root uint32, snapshots bool) error {
	if !v.enter(root) {
		return nil
	}
	n, err := v.s.node(root)
	if err != nil {
		return err
	}
	if !n.leaf {
		for _, id := range n.children {
			if err := v.tree(id, snapshots); err != nil {
				return err
			}
		}
		return nil
	}
	for i, key := range n.keys {
		if snapshots {
			if err := v.tree(get32(n.values[i], 0), false); err != nil {
				return err
			}
		} else if key[0] == objectKeyPrefix {
			if err := v.content(decodeObject(binary.BigEndian.Uint64(key[1:]), n.values[i])); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *PackFS) rebuild() error {
	v := &blockScanner{s: p.store, seen: make(map[uint32]bool)}
	v.mark(0)
	v.mark(1)
	if err := v.tree(p.root, false); err != nil {
		return err
	}
	if err := v.tree(p.snapshots, true); err != nil {
		return err
	}
	for view := range p.views {
		if err := v.tree(view.root, false); err != nil {
			return err
		}
	}
	for f := range p.files {
		if f.readOnly {
			if err := v.tree(f.root, false); err != nil {
				return err
			}
		} else if err := v.content(f.obj); err != nil {
			return err
		}
	}
	p.store.used = v.bitmap
	p.store.hint = firstAllocBlock
	p.store.end = v.end
	p.store.usedCount = v.count
	p.store.young = make(map[uint32]struct{})
	p.store.freed = make(map[uint32]struct{})
	p.store.oldGarbage = 0
	return nil
}
