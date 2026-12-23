// Package mediawrite applies block maps and relocates GPT partition tables
// on caller-owned streams. The host checks permissions, verifies the target,
// opens and closes devices, and selects the storage-specific writer count.
package mediawrite

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"
)

// BmapRange is one contiguous run of mapped blocks in a bmap file.
// First and Last are inclusive block indices.
type BmapRange struct {
	First    int64
	Last     int64
	Checksum string // hex-encoded SHA256 of the range's bytes
}

// Bmap is the parsed subset of a bmaptool v2.0 block-map file that we need to
// reconstruct an image: the block size, total image size, and the mapped
// ranges with their per-range checksums.
type Bmap struct {
	BlockSize int64
	ImageSize int64
	Ranges    []BmapRange
}

// xmlBmap mirrors the on-disk bmaptool XML format for unmarshalling.
type xmlBmap struct {
	ImageSize    int64  `xml:"ImageSize"`
	BlockSize    int64  `xml:"BlockSize"`
	ChecksumType string `xml:"ChecksumType"`
	Ranges       []struct {
		Checksum string `xml:"chksum,attr"`
		Value    string `xml:",chardata"`
	} `xml:"BlockMap>Range"`
}

// ParseBmap decodes a bmaptool v2.0 block-map file. It rejects checksum types
// other than sha256 (the only type the build emits) so callers fall back to dd
// rather than skipping verification.
func ParseBmap(data []byte) (*Bmap, error) {
	var x xmlBmap
	if err := xml.Unmarshal(data, &x); err != nil {
		return nil, fmt.Errorf("parsing bmap: %w", err)
	}
	if x.BlockSize <= 0 || x.ImageSize <= 0 {
		return nil, fmt.Errorf("bmap: invalid block size %d or image size %d", x.BlockSize, x.ImageSize)
	}
	if t := strings.ToLower(strings.TrimSpace(x.ChecksumType)); t != "sha256" {
		return nil, fmt.Errorf("bmap: unsupported checksum type %q", x.ChecksumType)
	}

	b := &Bmap{BlockSize: x.BlockSize, ImageSize: x.ImageSize}
	for _, r := range x.Ranges {
		first, last, err := parseRange(strings.TrimSpace(r.Value))
		if err != nil {
			return nil, err
		}
		b.Ranges = append(b.Ranges, BmapRange{
			First:    first,
			Last:     last,
			Checksum: strings.TrimSpace(r.Checksum),
		})
	}
	return b, nil
}

// BmapWriter configures a single write. Its zero value uses sequential
// writes and 4 MiB chunks. Multiple workers benefit seekable images on
// storage with write queue depth. A concurrent destination must implement
// independent WriteAt calls without a shared seek position.
type BmapWriter struct {
	ChunkSize int64
	Writers   int
}

func (w BmapWriter) chunkSize() int64 {
	if w.ChunkSize > 0 {
		return w.ChunkSize
	}
	return 4 << 20
}

// Apply reconstructs an image onto dst using the block map. It reads src
// (the decompressed image) strictly sequentially — src may be a pipe — and
// writes only mapped ranges via WriteAt, discarding bytes that fall in holes.
// Each mapped range's SHA256 is verified against the bmap; a mismatch aborts.
// progressFn is called with the cumulative number of uncompressed bytes
// consumed from src. Once the image is written, the stale data a previous
// installation left in its empty partitions is cleared (clearStalePartitions).
func (w BmapWriter) Apply(src io.Reader, dst io.WriterAt, b *Bmap, progressFn func(int64)) error {
	if progressFn == nil {
		progressFn = func(int64) {}
	}
	head := &headCapture{}
	src = io.TeeReader(src, head)
	buf := make([]byte, w.chunkSize())
	var consumed int64

	pos := int64(0) // next uncompressed byte offset we will read
	for _, r := range b.Ranges {
		start := r.First * b.BlockSize
		end := (r.Last + 1) * b.BlockSize
		if end > b.ImageSize {
			end = b.ImageSize
		}

		// Skip the hole before this range by reading and discarding.
		if start > pos {
			if err := discard(src, start-pos, buf, &consumed, progressFn); err != nil {
				return err
			}
			pos = start
		}

		// Stream the range to dst while hashing it.
		h := sha256.New()
		off := start
		for off < end {
			n := int64(len(buf))
			if rem := end - off; rem < n {
				n = rem
			}
			if _, err := io.ReadFull(src, buf[:n]); err != nil {
				return fmt.Errorf("reading mapped range at %d: %w", off, err)
			}
			if _, err := dst.WriteAt(buf[:n], off); err != nil {
				return fmt.Errorf("writing at %d: %w", off, err)
			}
			h.Write(buf[:n])
			off += n
			consumed += n
			progressFn(consumed)
		}
		pos = end

		if r.Checksum != "" {
			got := hex.EncodeToString(h.Sum(nil))
			if !strings.EqualFold(got, r.Checksum) {
				return fmt.Errorf("bmap: checksum mismatch for blocks %d-%d (got %s, want %s)",
					r.First, r.Last, got, r.Checksum)
			}
		}
	}

	// Drain any trailing holes so src is fully consumed (keeps the upstream
	// decompressor/pipe happy and makes progress reach 100%).
	if b.ImageSize > pos {
		if err := discard(src, b.ImageSize-pos, buf, &consumed, progressFn); err != nil {
			return err
		}
	}
	return clearStalePartitions(dst, ReadGPTBytes(head.buf), b)
}

// discard reads exactly n bytes from src and throws them away, updating the
// running consumed counter and progress.
func discard(src io.Reader, n int64, buf []byte, consumed *int64, progressFn func(int64)) error {
	for n > 0 {
		m := int64(len(buf))
		if n < m {
			m = n
		}
		read, err := io.ReadFull(src, buf[:m])
		if read > 0 {
			*consumed += int64(read)
			progressFn(*consumed)
			n -= int64(read)
		}
		if err != nil {
			return fmt.Errorf("reading hole: %w", err)
		}
	}
	return nil
}

// MappedBytes returns the total number of mapped (non-hole) bytes the block map
// describes — the exact amount ApplySeekable will write. Used to size the
// progress bar for the seekable path.
func MappedBytes(b *Bmap) int64 {
	var total int64
	for _, r := range b.Ranges {
		start := r.First * b.BlockSize
		end := (r.Last + 1) * b.BlockSize
		if end > b.ImageSize {
			end = b.ImageSize
		}
		if end > start {
			total += end - start
		}
	}
	return total
}

// bmapWrite is one decompressed chunk handed from the reader goroutine to a
// writer goroutine: the bytes and the device offset they belong at.
type bmapWrite struct {
	buf []byte
	off int64
}

// ApplySeekable reconstructs an image onto dst using the block map, reading
// only mapped ranges from a random-access source. It Seeks to each range's
// start, so the underlying seekable decoder never decodes hole frames — this is
// where the zero-block speedup comes from. Each range's SHA256 is verified
// against the bmap; a mismatch aborts. progressFn reports cumulative mapped
// bytes written; calls are serialized and monotonic.
//
// Decompression (CPU) and device writes (I/O) run in separate goroutines linked
// by a bounded buffer pool, so the device is never idle waiting for the next
// chunk to decompress and vice versa. The configured workers
// drain the pipeline, keeping the write queue deep on media that benefits. The
// seekable decoder is touched only by the single reader goroutine, honoring its
// "not safe for concurrent use" contract.
//
// Once every writer is done, the stale data a previous installation left in
// the image's empty partitions is cleared (clearStalePartitions).
func (w BmapWriter) ApplySeekable(src io.ReadSeeker, dst io.WriterAt, b *Bmap, progressFn func(int64)) error {
	if progressFn == nil {
		progressFn = func(int64) {}
	}
	chunkSize := w.chunkSize()
	workers := w.Writers
	if workers < 1 {
		workers = 1
	}
	// One reusable buffer per worker plus slack so the reader can run a couple
	// of chunks ahead. A buffer only returns to free once its WriteAt completes,
	// so the reader can never overwrite bytes still in flight.
	poolSize := workers + 2
	free := make(chan []byte, poolSize)
	for i := 0; i < poolSize; i++ {
		free <- make([]byte, chunkSize)
	}
	jobs := make(chan bmapWrite, workers)

	var progMu sync.Mutex
	var written int64
	report := func(n int) {
		progMu.Lock()
		written += int64(n)
		progressFn(written)
		progMu.Unlock()
	}

	g, ctx := errgroup.WithContext(context.Background())

	for i := 0; i < workers; i++ {
		g.Go(func() error {
			for job := range jobs {
				if _, err := dst.WriteAt(job.buf, job.off); err != nil {
					return fmt.Errorf("writing at %d: %w", job.off, err)
				}
				report(len(job.buf))
				free <- job.buf[:cap(job.buf)]
			}
			return nil
		})
	}

	g.Go(func() error {
		defer close(jobs)
		for _, r := range b.Ranges {
			start := r.First * b.BlockSize
			end := (r.Last + 1) * b.BlockSize
			if end > b.ImageSize {
				end = b.ImageSize
			}
			if end <= start {
				continue
			}
			if _, err := src.Seek(start, io.SeekStart); err != nil {
				return fmt.Errorf("seeking to %d: %w", start, err)
			}
			h := sha256.New()
			off := start
			for off < end {
				n := chunkSize
				if rem := end - off; rem < n {
					n = rem
				}
				var buf []byte
				select {
				case buf = <-free:
				case <-ctx.Done():
					return ctx.Err()
				}
				buf = buf[:n]
				if _, err := io.ReadFull(src, buf); err != nil {
					return fmt.Errorf("reading mapped range at %d: %w", off, err)
				}
				h.Write(buf) // hash on the reader goroutine, off the write path
				select {
				case jobs <- bmapWrite{buf: buf, off: off}:
				case <-ctx.Done():
					return ctx.Err()
				}
				off += n
			}
			if r.Checksum != "" {
				got := hex.EncodeToString(h.Sum(nil))
				if !strings.EqualFold(got, r.Checksum) {
					return fmt.Errorf("bmap: checksum mismatch for blocks %d-%d (got %s, want %s)",
						r.First, r.Last, got, r.Checksum)
				}
			}
		}
		return nil
	})

	if err := g.Wait(); err != nil {
		return err
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("seeking to the image's partition table: %w", err)
	}
	_, layout, err := readImageHead(src)
	if err != nil {
		return fmt.Errorf("reading the image's partition table: %w", err)
	}
	return clearStalePartitions(dst, layout, b)
}

// parseRange parses a bmap range token: either "N" or "N-M".
func parseRange(s string) (first, last int64, err error) {
	if s == "" {
		return 0, 0, fmt.Errorf("bmap: empty range")
	}
	dash := strings.IndexByte(s, '-')
	if dash < 0 {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("bmap: bad block number %q: %w", s, err)
		}
		return n, n, nil
	}
	first, err = strconv.ParseInt(s[:dash], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("bmap: bad range start %q: %w", s, err)
	}
	last, err = strconv.ParseInt(s[dash+1:], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("bmap: bad range end %q: %w", s, err)
	}
	if last < first {
		return 0, 0, fmt.Errorf("bmap: range end %d before start %d", last, first)
	}
	return first, last, nil
}

// gptBackupMaxBytes bounds a backup GPT: 32 sectors of entries plus the
// header, at 4096-byte sectors.
const gptBackupMaxBytes = 33 * 4096

// DataEndBeforeBackupGPT reports where an image's mapped data ends when
// its last mapped range looks like a backup GPT: a short range that ends the
// image. The drive need not reach that range (FitImage rewrites it at
// the drive's end), so this is a lower bound for what the drive must hold;
// the partition table, read once the image is local, gives the exact size.
func DataEndBeforeBackupGPT(b *Bmap) (int64, bool) {
	n := len(b.Ranges)
	if n < 2 {
		return 0, false
	}
	last := b.Ranges[n-1]
	start := last.First * b.BlockSize
	if (last.Last+1)*b.BlockSize < b.ImageSize || b.ImageSize-start > gptBackupMaxBytes {
		return 0, false
	}
	return min((b.Ranges[n-2].Last+1)*b.BlockSize, b.ImageSize), true
}
