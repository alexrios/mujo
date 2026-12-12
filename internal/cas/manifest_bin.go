package cas

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"sort"

	"github.com/klauspost/compress/zstd"
)

var (
	ovcmMagic = []byte{'O', 'V', 'C', 'M', 1}
	ovciMagic = []byte{'O', 'V', 'C', 'I', 1}
)

func putVarint(w *bytes.Buffer, v uint64) {
	var b [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(b[:], v)
	w.Write(b[:n])
}

func putStr(w *bytes.Buffer, s string) {
	putVarint(w, uint64(len(s)))
	w.WriteString(s)
}

func putDigest32(w *bytes.Buffer, d Digest) {
	if d.IsZero() {
		putVarint(w, 0)
		return
	}
	putVarint(w, 32)
	w.Write(d[:])
}

type binReader struct {
	b   []byte
	pos int
}

func (r *binReader) uvarint() (uint64, error) {
	v, n := binary.Uvarint(r.b[r.pos:])
	if n <= 0 {
		return 0, io.ErrUnexpectedEOF
	}
	r.pos += n
	return v, nil
}

func (r *binReader) byte1() (byte, error) {
	if r.pos >= len(r.b) {
		return 0, io.ErrUnexpectedEOF
	}
	v := r.b[r.pos]
	r.pos++
	return v, nil
}

func (r *binReader) str() (string, error) {
	n, err := r.uvarint()
	if err != nil {
		return "", err
	}
	if r.pos+int(n) > len(r.b) {
		return "", io.ErrUnexpectedEOF
	}
	s := string(r.b[r.pos : r.pos+int(n)])
	r.pos += int(n)
	return s, nil
}

func (r *binReader) digest32() (Digest, error) {
	n, err := r.uvarint()
	if err != nil {
		return ZeroDigest, err
	}
	if r.pos+int(n) > len(r.b) {
		return ZeroDigest, io.ErrUnexpectedEOF
	}
	raw := r.b[r.pos : r.pos+int(n)]
	r.pos += int(n)
	if n == 0 {
		return ZeroDigest, nil
	}
	if n == 32 {
		var d Digest
		copy(d[:], raw)
		return d, nil
	}
	return ParseDigest(string(raw))
}

// EncodeManifestOVCM encodes CommitManifest in compact binary OVCM v1 + Zstd format.
func EncodeManifestOVCM(m *CommitManifest) ([]byte, error) {
	var raw bytes.Buffer
	raw.Grow(len(m.Entries)*96 + 64)

	putStr(&raw, m.Parent)
	putVarint(&raw, uint64(len(m.Parents)))
	for _, p := range m.Parents {
		putStr(&raw, p)
	}

	keys := make([]string, 0, len(m.Entries))
	for k := range m.Entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	putVarint(&raw, uint64(len(keys)))
	for _, k := range keys {
		e := m.Entries[k]
		putStr(&raw, k)
		switch e.Type {
		case "D":
			raw.WriteByte(1)
		case "L":
			raw.WriteByte(2)
		default:
			raw.WriteByte(3)
		}
		putVarint(&raw, uint64(e.Mode))
		putVarint(&raw, e.Size)
		putDigest32(&raw, e.FileHash)
		putStr(&raw, e.Target)
		putStr(&raw, e.HardlinkTo)

		putVarint(&raw, uint64(len(e.Chunks)))
		for _, c := range e.Chunks {
			putDigest32(&raw, c)
		}

		putVarint(&raw, uint64(len(e.Extents)))
		for _, ext := range e.Extents {
			putVarint(&raw, ext.Offset)
			putVarint(&raw, ext.Length)
			putVarint(&raw, uint64(len(ext.Chunks)))
			for _, c := range ext.Chunks {
				putDigest32(&raw, c)
			}
		}

		putVarint(&raw, uint64(len(e.Xattrs)))
		if len(e.Xattrs) > 0 {
			xkeys := make([]string, 0, len(e.Xattrs))
			for xk := range e.Xattrs {
				xkeys = append(xkeys, xk)
			}
			sort.Strings(xkeys)
			for _, xk := range xkeys {
				putStr(&raw, xk)
				putStr(&raw, e.Xattrs[xk])
			}
		}
	}

	enc := zstdEncPool.Get().(*zstd.Encoder)
	defer zstdEncPool.Put(enc)
	out := make([]byte, len(ovcmMagic), len(ovcmMagic)+raw.Len()/3+64)
	copy(out, ovcmMagic)
	out = enc.EncodeAll(raw.Bytes(), out)
	return out, nil
}

// DecodeManifest transparently decodes OVCM v1 binary manifests or legacy JSON manifests.
func DecodeManifest(data []byte) (*CommitManifest, error) {
	if !bytes.HasPrefix(data, ovcmMagic) {
		var m CommitManifest
		if err := json.Unmarshal(data, &m); err != nil {
			return nil, err
		}
		if m.Entries == nil {
			m.Entries = make(map[string]ManifestEntry)
		}
		return &m, nil
	}

	dec := zstdDecPool.Get().(*zstd.Decoder)
	raw, err := dec.DecodeAll(data[len(ovcmMagic):], nil)
	zstdDecPool.Put(dec)
	if err != nil {
		return nil, fmt.Errorf("ovcm zstd decode: %w", err)
	}

	r := &binReader{b: raw}
	parent, err := r.str()
	if err != nil {
		return nil, err
	}
	np, err := r.uvarint()
	if err != nil {
		return nil, err
	}
	var parents []string
	if np > 0 {
		parents = make([]string, np)
		for i := range parents {
			parents[i], err = r.str()
			if err != nil {
				return nil, err
			}
		}
	}
	ne, err := r.uvarint()
	if err != nil {
		return nil, err
	}
	entries := make(map[string]ManifestEntry, ne)
	for i := uint64(0); i < ne; i++ {
		path, err := r.str()
		if err != nil {
			return nil, err
		}
		tb, err := r.byte1()
		if err != nil {
			return nil, err
		}
		tstr := "F"
		if tb == 1 {
			tstr = "D"
		} else if tb == 2 {
			tstr = "L"
		}
		mode, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		size, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		fhash, err := r.digest32()
		if err != nil {
			return nil, err
		}
		target, err := r.str()
		if err != nil {
			return nil, err
		}
		hl, err := r.str()
		if err != nil {
			return nil, err
		}
		nc, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		var chunks []Digest
		if nc > 0 {
			chunks = make([]Digest, nc)
			for j := range chunks {
				chunks[j], err = r.digest32()
				if err != nil {
					return nil, err
				}
			}
		}
		nexts, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		var extents []DataExtent
		if nexts > 0 {
			extents = make([]DataExtent, nexts)
			for j := range extents {
				off, err := r.uvarint()
				if err != nil {
					return nil, err
				}
				ln, err := r.uvarint()
				if err != nil {
					return nil, err
				}
				ec, err := r.uvarint()
				if err != nil {
					return nil, err
				}
				echunks := make([]Digest, ec)
				for k := range echunks {
					echunks[k], err = r.digest32()
					if err != nil {
						return nil, err
					}
				}
				extents[j] = DataExtent{Offset: off, Length: ln, Chunks: echunks}
			}
		}
		nx, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		var xattrs map[string]string
		if nx > 0 {
			xattrs = make(map[string]string, nx)
			for j := uint64(0); j < nx; j++ {
				xk, err := r.str()
				if err != nil {
					return nil, err
				}
				xv, err := r.str()
				if err != nil {
					return nil, err
				}
				xattrs[xk] = xv
			}
		}
		entries[path] = ManifestEntry{
			Type:       tstr,
			Mode:       uint32(mode),
			Size:       size,
			FileHash:   fhash,
			Target:     target,
			HardlinkTo: hl,
			Chunks:     chunks,
			Extents:    extents,
			Xattrs:     xattrs,
		}
	}

	return &CommitManifest{Parent: parent, Parents: parents, Entries: entries}, nil
}

// EncodeIndexOVCI encodes StoreIndex in compact binary OVCI v1 + Zstd format.
func EncodeIndexOVCI(idx *StoreIndex) ([]byte, error) {
	var raw bytes.Buffer
	raw.Grow(len(idx.Chunks)*72 + 16)
	putVarint(&raw, uint64(len(idx.Chunks)))
	for dig, loc := range idx.Chunks {
		putDigest32(&raw, dig)
		putStr(&raw, loc.PackID)
		putVarint(&raw, loc.Offset)
		putVarint(&raw, uint64(loc.CompLen))
		putVarint(&raw, uint64(loc.RawLen))
		if loc.Compress == "zstd" {
			raw.WriteByte(1)
		} else {
			raw.WriteByte(0)
		}
		putDigest32(&raw, loc.DeltaBase)
		raw.WriteByte(loc.DeltaDepth)
	}
	enc := zstdEncPool.Get().(*zstd.Encoder)
	defer zstdEncPool.Put(enc)
	out := make([]byte, len(ovciMagic), len(ovciMagic)+raw.Len()/2+64)
	copy(out, ovciMagic)
	out = enc.EncodeAll(raw.Bytes(), out)
	return out, nil
}

// DecodeIndex transparently decodes OVCI v1 binary index or legacy JSON index.
func DecodeIndex(data []byte) (*StoreIndex, error) {
	if !bytes.HasPrefix(data, ovciMagic) {
		var idx StoreIndex
		if err := json.Unmarshal(data, &idx); err != nil {
			return nil, err
		}
		if idx.Chunks == nil {
			idx.Chunks = make(map[Digest]ChunkLoc)
		}
		return &idx, nil
	}
	dec := zstdDecPool.Get().(*zstd.Decoder)
	raw, err := dec.DecodeAll(data[len(ovciMagic):], nil)
	zstdDecPool.Put(dec)
	if err != nil {
		return nil, fmt.Errorf("ovci zstd decode: %w", err)
	}
	r := &binReader{b: raw}
	n, err := r.uvarint()
	if err != nil {
		return nil, err
	}
	chunks := make(map[Digest]ChunkLoc, n)
	for i := uint64(0); i < n; i++ {
		dig, err := r.digest32()
		if err != nil {
			return nil, err
		}
		pid, err := r.str()
		if err != nil {
			return nil, err
		}
		off, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		clen, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		rlen, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		cb, err := r.byte1()
		if err != nil {
			return nil, err
		}
		comp := "none"
		if cb == 1 {
			comp = "zstd"
		}
		dbase, err := r.digest32()
		if err != nil {
			return nil, err
		}
		ddepth, err := r.byte1()
		if err != nil {
			return nil, err
		}
		chunks[dig] = ChunkLoc{
			PackID:     pid,
			Offset:     off,
			CompLen:    uint32(clen),
			RawLen:     uint32(rlen),
			Compress:   comp,
			DeltaBase:  dbase,
			DeltaDepth: ddepth,
		}
	}
	return &StoreIndex{Chunks: chunks}, nil
}
