package packfs

import (
	"encoding/binary"
	"io"
)

const (
	rootID uint64 = 1

	maxInlineSize    = 512
	directBlockCount = 8
	maxDirectSize    = directBlockCount * blockSize
	mapEntryCount    = blockSize / 4
	objectHeaderSize = 13
)

// object 用长度决定存储档位，目录的父 ID 用于阻止循环重命名。
type object struct {
	id       uint64
	parent   uint64
	dir      bool
	size     uint32
	inline   []byte
	direct   [directBlockCount]uint32
	indirect uint32
	linked   bool
}

func decodeObject(id uint64, b []byte) *object {
	o := &object{
		id:     id,
		dir:    b[0] == 1,
		parent: binary.LittleEndian.Uint64(b[1:9]),
		size:   get32(b, 9),
		linked: true,
	}
	switch {
	case o.size <= maxInlineSize:
		o.inline = append([]byte(nil), b[objectHeaderSize:]...)
	case o.size <= maxDirectSize:
		for i := range o.direct {
			o.direct[i] = get32(b, objectHeaderSize+i*4)
		}
	default:
		o.indirect = get32(b, objectHeaderSize)
	}
	return o
}

func (o *object) encode() []byte {
	size := objectHeaderSize
	switch {
	case o.size <= maxInlineSize:
		size += int(o.size)
	case o.size <= maxDirectSize:
		size += directBlockCount * 4
	default:
		size += 4
	}
	b := make([]byte, size)
	if o.dir {
		b[0] = 1
	}
	binary.LittleEndian.PutUint64(b[1:9], o.parent)
	put32(b, 9, o.size)
	switch {
	case o.size <= maxInlineSize:
		copy(b[objectHeaderSize:], o.inline)
	case o.size <= maxDirectSize:
		for i, id := range o.direct {
			put32(b, objectHeaderSize+i*4, id)
		}
	default:
		put32(b, objectHeaderSize, o.indirect)
	}
	return b
}

func (s *blockStore) dataID(o *object, index uint32) (uint32, error) {
	if o.size <= maxDirectSize {
		return o.direct[index], nil
	}
	if o.indirect == 0 {
		return 0, nil
	}
	firstMap, err := s.read(o.indirect)
	if err != nil {
		return 0, err
	}
	second := get32(firstMap, int(index/mapEntryCount)*4)
	if second == 0 {
		return 0, nil
	}
	secondMap, err := s.read(second)
	if err != nil {
		return 0, err
	}
	return get32(secondMap, int(index%mapEntryCount)*4), nil
}

func (s *blockStore) setDataID(o *object, index, id uint32) error {
	if o.size <= maxDirectSize {
		o.direct[index] = id
		return nil
	}
	first, firstMap, err := s.cow(o.indirect)
	if err != nil {
		return err
	}
	o.indirect = first
	pos := int(index/mapEntryCount) * 4
	second, secondMap, err := s.cow(get32(firstMap, pos))
	if err != nil {
		return err
	}
	put32(firstMap, pos, second)
	put32(secondMap, int(index%mapEntryCount)*4, id)
	return nil
}

func (s *blockStore) readContent(o *object, dst []byte, off int64) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	if off >= int64(o.size) {
		return 0, io.EOF
	}
	limit := len(dst)
	if int64(limit) > int64(o.size)-off {
		limit = int(int64(o.size) - off)
	}
	if o.size <= maxInlineSize {
		copy(dst[:limit], o.inline[int(off):int(off)+limit])
		if limit < len(dst) {
			return limit, io.EOF
		}
		return limit, nil
	}
	n := 0
	for n < limit {
		pos := off + int64(n)
		index := uint32(pos / blockSize)
		start := int(pos % blockSize)
		count := min(limit-n, blockSize-start)
		id, err := s.dataID(o, index)
		if err != nil {
			return n, err
		}
		if id == 0 {
			clear(dst[n : n+count])
		} else {
			b, err := s.read(id)
			if err != nil {
				return n, err
			}
			copy(dst[n:n+count], b[start:start+count])
		}
		n += count
	}
	if limit < len(dst) {
		return n, io.EOF
	}
	return n, nil
}

// resizeContent 在缩小时清掉末块尾部，并撤下多余映射，保证重新扩展只能读到零。
func (s *blockStore) resizeContent(o *object, size uint32) error {
	oldSize := o.size
	if size == oldSize {
		return nil
	}
	if size <= maxInlineSize {
		return s.shrinkToInline(o, size, oldSize)
	}
	if oldSize <= maxInlineSize {
		return s.growFromInline(o, size)
	}
	if size < oldSize && size%blockSize != 0 {
		if err := s.zeroTailBlock(o, size); err != nil {
			return err
		}
	}
	if oldSize <= maxDirectSize && size > maxDirectSize {
		return s.promoteToIndirect(o, size)
	}
	if oldSize > maxDirectSize && size <= maxDirectSize {
		if err := s.demoteToDirect(o, size); err != nil {
			return err
		}
	} else if size < oldSize && o.indirect != 0 {
		if err := s.shrinkIndirect(o, size); err != nil {
			return err
		}
	}
	if size <= maxDirectSize {
		for i := (size + blockSize - 1) / blockSize; i < directBlockCount; i++ {
			s.free(o.direct[i])
			o.direct[i] = 0
		}
	}
	o.size = size
	return nil
}

func (s *blockStore) shrinkToInline(o *object, size, oldSize uint32) error {
	b := make([]byte, int(size))
	if size != 0 {
		if _, err := s.readContent(o, b[:min(size, oldSize)], 0); err != nil {
			return err
		}
	}
	if err := s.freeContent(o); err != nil {
		return err
	}
	o.size = size
	o.inline = b
	o.direct = [directBlockCount]uint32{}
	o.indirect = 0
	return nil
}

func (s *blockStore) growFromInline(o *object, size uint32) error {
	old := o.inline
	o.inline = nil
	o.size = size
	if len(old) != 0 {
		id, err := s.alloc(old)
		if err != nil {
			return err
		}
		if err := s.setDataID(o, 0, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *blockStore) zeroTailBlock(o *object, size uint32) error {
	index := size / blockSize
	id, err := s.dataID(o, index)
	if err != nil {
		return err
	}
	if id == 0 {
		return nil
	}
	next, b, err := s.cow(id)
	if err != nil {
		return err
	}
	clear(b[int(size%blockSize):])
	return s.setDataID(o, index, next)
}

func (s *blockStore) promoteToIndirect(o *object, size uint32) error {
	direct := o.direct
	o.direct = [directBlockCount]uint32{}
	o.size = size
	for i, id := range direct {
		if id != 0 {
			if err := s.setDataID(o, uint32(i), id); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *blockStore) demoteToDirect(o *object, size uint32) error {
	keep := (size + blockSize - 1) / blockSize
	for i := uint32(0); i < keep; i++ {
		id, err := s.dataID(o, i)
		if err != nil {
			return err
		}
		o.direct[i] = id
	}
	if err := s.freeIndirect(o.indirect, keep); err != nil {
		return err
	}
	o.indirect = 0
	return nil
}

func (s *blockStore) shrinkIndirect(o *object, size uint32) error {
	keep := (uint64(size) + blockSize - 1) / blockSize
	first, firstMap, err := s.cow(o.indirect)
	if err != nil {
		return err
	}
	o.indirect = first
	for i := 0; i < mapEntryCount; i++ {
		id := get32(firstMap, i*4)
		if id == 0 {
			continue
		}
		if uint64(i)*mapEntryCount >= keep {
			if err := s.freeSecond(id, 0); err != nil {
				return err
			}
			put32(firstMap, i*4, 0)
			continue
		}
		if uint64(i+1)*mapEntryCount > keep {
			second, secondMap, err := s.cow(id)
			if err != nil {
				return err
			}
			put32(firstMap, i*4, second)
			tail := int(keep % mapEntryCount)
			for j := tail; j < mapEntryCount; j++ {
				s.free(get32(secondMap, j*4))
			}
			clear(secondMap[tail*4:])
			if allZero(secondMap) {
				s.free(second)
				put32(firstMap, i*4, 0)
			}
		}
	}
	if allZero(firstMap) {
		s.free(first)
		o.indirect = 0
	}
	return nil
}

// freeContent 在对象或存储档位撤下内容时登记释放，读取映射但不读取数据块。
func (s *blockStore) freeContent(o *object) error {
	if o.size <= maxInlineSize {
		return nil
	}
	if o.size > maxDirectSize {
		return s.freeIndirect(o.indirect, 0)
	}
	for _, id := range o.direct {
		s.free(id)
	}
	return nil
}

// freeIndirect 撤下映射页，转成直接块时保留已经转移给对象的前几个数据块。
func (s *blockStore) freeIndirect(root, keep uint32) error {
	if root == 0 {
		return nil
	}
	firstMap, err := s.read(root)
	if err != nil {
		return err
	}
	for i := uint32(0); i < mapEntryCount; i++ {
		id := get32(firstMap, int(i)*4)
		start := uint32(0)
		if keep > i*mapEntryCount {
			start = min(mapEntryCount, keep-i*mapEntryCount)
		}
		if err := s.freeSecond(id, start); err != nil {
			return err
		}
	}
	s.free(root)
	return nil
}

func (s *blockStore) freeSecond(id, start uint32) error {
	if id == 0 {
		return nil
	}
	secondMap, err := s.read(id)
	if err != nil {
		return err
	}
	for i := start; i < mapEntryCount; i++ {
		s.free(get32(secondMap, int(i)*4))
	}
	s.free(id)
	return nil
}

func allZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func (s *blockStore) writeContent(o *object, src []byte, off int64) (int, error) {
	if len(src) == 0 {
		return 0, nil
	}
	end := uint32(off + int64(len(src)))
	if end > o.size {
		if err := s.resizeContent(o, end); err != nil {
			return 0, err
		}
	}
	if o.size <= maxInlineSize {
		return copy(o.inline[int(off):], src), nil
	}
	n := 0
	for n < len(src) {
		pos := off + int64(n)
		index := uint32(pos / blockSize)
		start := int(pos % blockSize)
		count := min(len(src)-n, blockSize-start)
		id, err := s.dataID(o, index)
		if err != nil {
			return n, err
		}
		var next uint32
		var b []byte
		_, owned := s.owned[id]
		if start == 0 && count == blockSize && !owned {
			next, err = s.alloc(nil)
			b = s.dirty[next]
			if err == nil {
				s.free(id)
			}
		} else {
			next, b, err = s.cow(id)
		}
		if err != nil {
			return n, err
		}
		copy(b[start:start+count], src[n:n+count])
		if err := s.setDataID(o, index, next); err != nil {
			return n, err
		}
		n += count
		if err := s.spill(); err != nil {
			return n, err
		}
	}
	return n, nil
}
