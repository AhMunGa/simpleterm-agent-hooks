// Package sqlite reads single rows out of a SQLite database that another program has open and writes: an
// agent's own store. Read only, in the pages the row stands in: no lock is taken, no file is made and
// nothing waits, so the agent never notices. The standard library has no SQLite, and a server need not
// have its command.
//
// A read belongs to one moment (Open): the frames of the write-ahead log up to the last commit that the
// wal-index (-shm) names, over the database file. Read tells whether the store moved under it, and
// reads again. (File formats: sqlite.org/fileformat2.html, sqlite.org/walformat.html.)
package sqlite

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"github.com/AhMunGa/simpleterm-agent-hooks/internal/sys"
)

// ErrNone: the table has no such row.
var ErrNone = errors.New("no such row")

var (
	errForm    = errors.New("not a form of a database that is known")
	errChanged = errors.New("the store changed under the read")
)

const (
	tries      = 4
	maxDepth   = 12      // of a tree
	maxValue   = 1 << 20 // of a row, read at most
	frameHead  = 24
	walHead    = 32
	indexHead  = 136
	firstBlock = 4062 // page numbers in the wal-index's first block, and in each one after it
	nextBlock  = 4096
	blockSize  = 32768
	maxFrames  = 1 << 20
)

// DB is one moment of a database.
type DB struct {
	db, wal, shm *os.File
	size, usable int
	frames       []uint32 // the page of each frame of the log, up to the last commit
	salt         []byte
	order        binary.ByteOrder
	alone        os.FileInfo // without a log: the file as it was, and the wal-index that was left behind (nil: none)
	left         []byte
	pages        map[uint32][]byte
}

// Read opens the database at path and gives its moment to look, which may run again: only what it did
// last counts.
func Read(path string, look func(*DB) error) error {
	var err error
	for k := range tries {
		if k > 0 {
			time.Sleep(5 * time.Millisecond)
		}
		var d *DB
		if d, err = open(path); err == nil {
			err = look(d)
			// What fails on bytes that make no sense may have met a page half written.
			if moved := d.moved(); moved {
				err = errChanged
			}
			d.close()
		}
		if err == nil || !errors.Is(err, errChanged) {
			return err
		}
	}
	return err
}

func open(path string) (d *DB, err error) {
	d = &DB{pages: map[uint32][]byte{}}
	defer func() {
		if err != nil {
			d.close()
		}
	}()
	if d.db, err = sys.Open(path); err != nil {
		return d, err
	}
	head, err := at(d.db, 0, 100)
	if err != nil || string(head[:16]) != "SQLite format 3\x00" {
		return d, errForm
	}
	if d.size = int(binary.BigEndian.Uint16(head[16:])); d.size == 1 {
		d.size = 65536
	}
	if d.usable = d.size - int(head[20]); d.size < 512 || d.usable < 480 {
		return d, errForm
	}
	if d.shm, err = sys.Open(path + "-shm"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return d, err
	}
	if sys.Size(path+"-wal") >= walHead {
		if d.shm == nil {
			return d, errForm // what is only in the log cannot be told from what was never written
		}
		return d, d.pin(path)
	}
	// Nobody has it open, or nothing was written since its log was emptied.
	if d.shm != nil {
		if d.left, err = d.index(); err != nil {
			return d, err
		}
	}
	d.alone, err = d.db.Stat()
	return d, err
}

// pin takes the moment of the last commit.
func (d *DB) pin(path string) error {
	head, err := d.index()
	if err != nil {
		return err
	}
	if !bytes.Equal(head[:48], head[48:96]) {
		return errChanged // a writer is between its two copies
	}
	if d.order = binary.LittleEndian; d.order.Uint32(head) != 3007000 {
		if d.order = binary.BigEndian; d.order.Uint32(head) != 3007000 {
			return errForm
		}
	}
	last := int(d.order.Uint32(head[16:]))
	if head[12] == 0 || last > maxFrames {
		return errForm
	}
	d.salt = bytes.Clone(head[32:40])
	if last == 0 {
		return nil
	}
	if d.wal, err = sys.Open(path + "-wal"); err != nil {
		return errChanged
	}
	if h, err := at(d.wal, 0, walHead); err != nil || !bytes.Equal(h[16:24], d.salt) || int(binary.BigEndian.Uint32(h[8:])) != d.size {
		return errChanged
	}
	for block := 0; len(d.frames) < last; block++ {
		off, n := int64(indexHead), firstBlock
		if block > 0 {
			off, n = int64(block)*blockSize, nextBlock
		}
		n = min(n, last-len(d.frames))
		b, err := at(d.shm, off, 4*n)
		if err != nil {
			return errChanged
		}
		for k := range n {
			d.frames = append(d.frames, d.order.Uint32(b[4*k:]))
		}
	}
	return nil
}

// index is the wal-index's head but for its lock bytes (120 to 127), which Windows lets nobody read while
// they are held.
func (d *DB) index() ([]byte, error) {
	b, err := at(d.shm, 0, 120)
	if err != nil {
		return nil, errForm
	}
	tried, err := at(d.shm, 128, 4)
	if err != nil {
		return nil, errForm
	}
	return append(append(b, make([]byte, 8)...), tried...), nil
}

// moved tells whether what was read may mix two moments: the log began anew, or frames after the moment were
// copied into the file. Neither new commits nor a copy of the moment's own frames do harm.
func (d *DB) moved() bool {
	if d.alone != nil {
		st, err := sys.Stat(d.db.Name())
		if err != nil || st.Size() != d.alone.Size() || !st.ModTime().Equal(d.alone.ModTime()) || sys.Size(d.db.Name()+"-wal") >= walHead {
			return true
		}
		if d.shm == nil {
			return sys.IsFile(d.db.Name() + "-shm")
		}
		now, err := d.index()
		return err != nil || !bytes.Equal(now, d.left)
	}
	head, err := d.index()
	return err != nil || !bytes.Equal(head[32:40], d.salt) || !bytes.Equal(head[80:88], d.salt) ||
		int(d.order.Uint32(head[128:])) > len(d.frames) || int(d.order.Uint32(head[96:])) > len(d.frames)
}

func (d *DB) close() {
	for _, f := range [...]*os.File{d.db, d.wal, d.shm} {
		if f != nil {
			_ = f.Close()
		}
	}
}

func at(f *os.File, off int64, n int) ([]byte, error) {
	b := make([]byte, n)
	_, err := io.ReadFull(io.NewSectionReader(f, off, int64(n)), b)
	return b, err
}

// page is a page (from 1) as it is in this moment.
func (d *DB) page(n uint32) ([]byte, error) {
	if b := d.pages[n]; b != nil {
		return b, nil
	}
	if n == 0 {
		return nil, errForm
	}
	f, off := d.db, int64(n-1)*int64(d.size)
	for k := len(d.frames) - 1; k >= 0; k-- {
		if d.frames[k] == n {
			f, off = d.wal, walHead+int64(k)*int64(frameHead+d.size)+frameHead
			break
		}
	}
	b, err := at(f, off, d.size)
	if err != nil {
		return nil, errForm
	}
	d.pages[n] = b
	return b, nil
}

// --- trees ---------------------------------------------------------------------------------------

const (
	indexInner = 0x02
	tableInner = 0x05
	indexLeaf  = 0x0a
	tableLeaf  = 0x0d
)

// node is a page of a tree: its cells, and the page after the last of them (0: a leaf).
type node struct {
	kind  byte
	b     []byte
	cells int
	list  int
	right uint32
}

func (d *DB) node(n uint32) (t node, err error) {
	if t.b, err = d.page(n); err != nil {
		return t, err
	}
	h := 0
	if n == 1 {
		h = 100
	}
	t.kind, t.cells, t.list = t.b[h], int(binary.BigEndian.Uint16(t.b[h+3:])), h+8
	switch t.kind {
	case tableInner, indexInner:
		t.right, t.list = binary.BigEndian.Uint32(t.b[h+8:]), h+12
	case tableLeaf, indexLeaf:
	default:
		return t, errForm
	}
	if t.list+2*t.cells > len(t.b) {
		return t, errForm
	}
	return t, nil
}

// cell is where cell k begins.
func (t node) cell(k int) ([]byte, error) {
	off := int(binary.BigEndian.Uint16(t.b[t.list+2*k:]))
	if off < t.list || off+4 > len(t.b) {
		return nil, errForm
	}
	return t.b[off:], nil
}

// varint is the number b begins with, and how long it is: 0 for one that is cut.
func varint(b []byte) (v uint64, n int) {
	for n < len(b) && n < 8 {
		v = v<<7 | uint64(b[n]&0x7f)
		if n++; b[n-1] < 0x80 {
			return v, n
		}
	}
	if n == 8 && n < len(b) {
		return v<<8 | uint64(b[8]), 9
	}
	return 0, 0
}

// rowCell takes a table leaf's cell apart: the row's number and what it holds.
func (d *DB) rowCell(c []byte) (id int64, p payload, err error) {
	size, n := varint(c)
	if n == 0 {
		return 0, p, errForm
	}
	row, m := varint(c[n:])
	if m == 0 {
		return 0, p, errForm
	}
	p, err = d.payload(c[n+m:], size, d.usable-35)
	return int64(row), p, err
}

// payload is a record: what stands of it in its cell, and the page where it goes on.
type payload struct {
	d    *DB
	b    []byte
	size int
	next uint32
}

func (d *DB) payload(c []byte, size uint64, most int) (p payload, err error) {
	if size > maxValue*64 {
		return p, errForm
	}
	p = payload{d: d, size: int(size)}
	here := p.size
	if here > most {
		least := (d.usable-12)*32/255 - 23
		if here = least + (p.size-least)%(d.usable-4); here > most {
			here = least
		}
	}
	if here > len(c) {
		return p, errForm
	}
	if p.b = c[:here:here]; here < p.size {
		if here+4 > len(c) {
			return p, errForm
		}
		p.next = binary.BigEndian.Uint32(c[here:])
	}
	return p, nil
}

// upTo reads on until n bytes of the record are there.
func (p *payload) upTo(n int) error {
	if n > p.size || n > maxValue {
		return errForm
	}
	for len(p.b) < n {
		b, err := p.d.page(p.next)
		if err != nil {
			return err
		}
		p.next = binary.BigEndian.Uint32(b)
		p.b = append(p.b, b[4:4+min(p.d.usable-4, p.size-len(p.b))]...)
	}
	return nil
}

// values gives the first n values of the record one after the other, as far as each says.
func (p *payload) values(want func(k int) bool, each func(k int, v Value)) error {
	if err := p.upTo(min(p.size, 9)); err != nil {
		return err
	}
	head, n := varint(p.b)
	if n == 0 || int(head) > p.size {
		return errForm
	}
	if err := p.upTo(int(head)); err != nil {
		return err
	}
	at := int(head)
	for k := 0; n < int(head); k++ {
		kind, m := varint(p.b[n:head])
		if m == 0 {
			return errForm
		}
		n += m
		size := sizeOf(kind)
		if want(k) {
			if err := p.upTo(at + size); err != nil {
				return err
			}
			each(k, valueOf(kind, p.b[at:at+size]))
		}
		if at += size; at > p.size {
			return errForm
		}
	}
	return nil
}

func sizeOf(kind uint64) int {
	switch {
	case kind <= 4:
		return int(kind)
	case kind == 5:
		return 6
	case kind == 6 || kind == 7:
		return 8
	case kind < 12:
		return 0
	}
	return int(min(kind-12, maxValue*64) / 2)
}

// Value is a value of a row: a number, or a text's or a blob's bytes. Null has neither.
type Value struct {
	Int  int64
	Text string
	Null bool
}

func valueOf(kind uint64, b []byte) (v Value) {
	switch {
	case kind == 0:
		v.Null = true
	case kind == 9:
		v.Int = 1
	case kind >= 12:
		v.Text = string(b)
	case kind >= 1 && kind <= 6:
		v.Int = int64(int8(b[0]))
		for _, c := range b[1:] {
			v.Int = v.Int<<8 | int64(c)
		}
	}
	return v
}

// --- rows ----------------------------------------------------------------------------------------

// table is what the schema says of a table: where it begins, its columns, and its own index over its key.
type table struct {
	root, key uint32
	columns   []string
}

func (d *DB) table(name string) (t table, err error) {
	err = d.each(1, 0, func(p payload) error {
		var v [5]Value
		if err := p.values(func(k int) bool { return k < len(v) }, func(k int, x Value) { v[k] = x }); err != nil {
			return err
		}
		switch {
		case v[0].Text == "table" && v[1].Text == name:
			t.root, t.columns = uint32(v[3].Int), columns(v[4].Text)
		case v[0].Text == "index" && v[2].Text == name && v[1].Text == "sqlite_autoindex_"+name+"_1":
			t.key = uint32(v[3].Int)
		}
		return nil
	})
	if err == nil && t.root == 0 {
		err = errForm
	}
	return t, err
}

// each goes through all rows of a small table.
func (d *DB) each(root uint32, depth int, row func(payload) error) error {
	t, err := d.node(root)
	if err != nil || depth > maxDepth || (t.kind != tableInner && t.kind != tableLeaf) {
		return errors.Join(err, errIf(err == nil, errForm))
	}
	for k := range t.cells {
		c, err := t.cell(k)
		if err != nil {
			return err
		}
		if t.kind == tableInner {
			err = d.each(binary.BigEndian.Uint32(c), depth+1, row)
		} else {
			var p payload
			if _, p, err = d.rowCell(c); err == nil {
				err = row(p)
			}
		}
		if err != nil {
			return err
		}
	}
	if t.kind == tableInner {
		return d.each(t.right, depth+1, row)
	}
	return nil
}

func errIf(is bool, err error) error {
	if is {
		return err
	}
	return nil
}

// Row are the named values of the row with number id. ErrNone: there is none.
func (d *DB) Row(name string, id int64, names ...string) ([]Value, error) {
	t, err := d.table(name)
	if err != nil {
		return nil, err
	}
	return d.row(t, id, names)
}

func (d *DB) row(t table, id int64, names []string) ([]Value, error) {
	at := map[int]int{}
	for k, n := range names {
		c := -1
		for i, have := range t.columns {
			if strings.EqualFold(have, n) {
				c = i
			}
		}
		if c < 0 {
			return nil, errForm
		}
		at[c] = k
	}
	n := t.root
	for range maxDepth {
		p, err := d.node(n)
		if err != nil {
			return nil, err
		}
		if p.kind == tableInner {
			n = p.right
			for k := range p.cells {
				c, err := p.cell(k)
				if err != nil {
					return nil, err
				}
				if last, m := varint(c[4:]); m == 0 {
					return nil, errForm
				} else if id <= int64(last) {
					n = binary.BigEndian.Uint32(c)
					break
				}
			}
			continue
		}
		if p.kind != tableLeaf {
			return nil, errForm
		}
		for k := range p.cells {
			c, err := p.cell(k)
			if err != nil {
				return nil, err
			}
			row, rec, err := d.rowCell(c)
			if err != nil {
				return nil, err
			}
			if row != id {
				continue
			}
			// (A column that came to the table after the row has no value in it.)
			out := make([]Value, len(names))
			for k := range out {
				out[k].Null = true
			}
			return out, rec.values(func(k int) bool { _, is := at[k]; return is }, func(k int, v Value) { out[at[k]] = v })
		}
		return nil, ErrNone
	}
	return nil, errForm
}

// RowOf is Row for the table whose key is a text.
func (d *DB) RowOf(name, key string, names ...string) ([]Value, error) {
	t, err := d.table(name)
	if err != nil {
		return nil, err
	}
	n := t.key
	for range maxDepth {
		p, err := d.node(n)
		if err != nil {
			return nil, err
		}
		if p.kind != indexInner && p.kind != indexLeaf {
			return nil, errForm
		}
		n = p.right
		for k := range p.cells {
			c, err := p.cell(k)
			if err != nil {
				return nil, err
			}
			left := uint32(0)
			if p.kind == indexInner {
				left, c = binary.BigEndian.Uint32(c), c[4:]
			}
			size, m := varint(c)
			if m == 0 {
				return nil, errForm
			}
			rec, err := d.payload(c[m:], size, (d.usable-12)*64/255-23)
			if err != nil {
				return nil, err
			}
			var v [2]Value
			if err = rec.values(func(k int) bool { return k < 2 }, func(k int, x Value) { v[k] = x }); err != nil {
				return nil, err
			}
			if v[0].Text == key {
				return d.row(t, v[1].Int, names)
			}
			if key < v[0].Text {
				n = left
				break
			}
		}
		if p.kind == indexLeaf {
			return nil, ErrNone
		}
	}
	return nil, errForm
}

// columns are the names of a table's columns, in the order of its rows, from the words that made it.
func columns(sql string) (names []string) {
	_, s, _ := strings.Cut(sql, "(")
	depth, quote, from := 0, byte(0), 0
	add := func(def string) {
		name, _, _ := strings.Cut(strings.TrimSpace(def), " ")
		if len(name) > 1 && strings.IndexByte("`\"[", name[0]) >= 0 {
			end := name[0]
			if end == '[' {
				end = ']'
			}
			name, _, _ = strings.Cut(strings.TrimSpace(def)[1:], string(end))
		} else {
			name, _, _ = strings.Cut(name, "(")
			switch strings.ToUpper(name) {
			case "PRIMARY", "UNIQUE", "CHECK", "FOREIGN", "CONSTRAINT":
				return
			}
		}
		if name != "" {
			names = append(names, name)
		}
	}
	for k := 0; k < len(s); k++ {
		switch c := s[k]; {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"' || c == '`':
			quote = c
		case c == '[':
			quote = ']'
		case c == '(':
			depth++
		case c == ')' && depth == 0:
			add(s[from:k])
			return names
		case c == ')':
			depth--
		case c == ',' && depth == 0:
			add(s[from:k])
			from = k + 1
		}
	}
	return names
}
