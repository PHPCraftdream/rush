package clipstream

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"log/slog"
	"sync"
)

const (
	// maxStreamLine bounds one output line (a tool result may carry base64
	// images); a longer one is cut to oversizedLineHead bytes.
	maxStreamLine     = 32 * 1024 * 1024
	oversizedLineHead = 4 * 1024
)

// scanLines emits each line of r without its line ending. A line over limit
// does not end the stream: only its head is emitted, which still names the
// event type.
func scanLines(r io.Reader, limit int, emit func([]byte)) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var line []byte
	cut := false
	for {
		chunk, err := br.ReadSlice('\n')
		if !cut {
			line = append(line, chunk...)
			if len(bytes.TrimSuffix(line, []byte("\n"))) > limit {
				slog.Warn("cliprovider: output line over the limit, keeping its head", "limit", limit)
				line, cut = line[:min(len(line), oversizedLineHead, limit)], true
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err == nil || len(line) > 0 {
			emit(bytes.Clone(bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))))
			line, cut = line[:0], false
			if cap(line) > 1024*1024 {
				line = nil
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// mergeLines copies every source into dst keeping each source's lines whole.
// stdout and stderr of a NoPTY child share one reader; a chunk-wise io.Copy of
// two concurrent sources splices one stream into the middle of the other's
// long line, which breaks the JSON event (lost failure evidence). The returned
// wait blocks until all sources reached EOF or a write failed. A line over
// maxStreamLine is flushed in pieces.
func mergeLines(dst io.Writer, srcs ...io.Reader) (wait func()) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	wg.Add(len(srcs))
	for _, src := range srcs {
		go func(src io.Reader) {
			defer wg.Done()
			copyWholeLines(&mu, dst, src)
		}(src)
	}
	return wg.Wait
}

func copyWholeLines(mu *sync.Mutex, dst io.Writer, src io.Reader) {
	r := bufio.NewReaderSize(src, 64*1024)
	var line []byte
	flush := func() bool {
		if len(line) == 0 {
			return true
		}
		mu.Lock()
		_, err := dst.Write(line)
		mu.Unlock()
		line = line[:0]
		return err == nil
	}
	for {
		chunk, err := r.ReadSlice('\n')
		line = append(line, chunk...)
		switch {
		case err == nil:
			if !flush() {
				return
			}
		case errors.Is(err, bufio.ErrBufferFull):
			if len(line) >= maxStreamLine && !flush() {
				return
			}
		default:
			flush()
			return
		}
	}
}
