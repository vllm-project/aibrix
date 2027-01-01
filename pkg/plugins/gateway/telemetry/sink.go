/*
Copyright 2026 The Aibrix Team.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package telemetry

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"k8s.io/klog/v2"
)

const (
	dropReasonBufferFull = "buffer_full"
	dropReasonWriteError = "write_error"

	sinkWriteBufferBytes = 64 * 1024
)

// PerformanceRecordSink receives value-copied RequestPerformanceRecord
// observations from PerformanceCollector. Implementations must be safe for
// concurrent calls and must never block the caller on the ext_proc hot path.
type PerformanceRecordSink interface {
	Record(rec RequestPerformanceRecord)
}

// AsyncRecordSink buffers RequestPerformanceRecord values in a bounded channel
// and drains them as compact JSONL lines on a single background goroutine.
// Record never blocks: when the buffer is saturated, records are dropped and
// onDrop("buffer_full") is invoked.
type AsyncRecordSink struct {
	mu        sync.RWMutex
	closed    bool
	ch        chan RequestPerformanceRecord
	done      chan struct{}
	closeOnce sync.Once
	onDrop    func(reason string)
	errCount  atomic.Uint64
}

// NewAsyncRecordSink starts a background JSONL writer writing to w with a
// bounded channel of capacity bufferSize (defaulting to DefaultSinkBufferSize).
// If closer is non-nil, it is closed after the final flush in Close.
func NewAsyncRecordSink(w io.Writer, closer io.Closer, bufferSize int, onDrop func(reason string)) *AsyncRecordSink {
	if bufferSize <= 0 {
		bufferSize = DefaultSinkBufferSize
	}
	s := &AsyncRecordSink{
		ch:     make(chan RequestPerformanceRecord, bufferSize),
		done:   make(chan struct{}),
		onDrop: onDrop,
	}
	go s.drain(w, closer)
	return s
}

// Record enqueues rec without blocking. If the bounded channel is full or the
// sink is already closed, the record is dropped immediately.
func (s *AsyncRecordSink) Record(rec RequestPerformanceRecord) {
	if s == nil {
		return
	}
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return
	}
	select {
	case s.ch <- rec:
	default:
		s.drop(dropReasonBufferFull)
	}
	s.mu.RUnlock()
}

// Close stops accepting new records, flushes all buffered records to the
// underlying writer, and closes any owned io.Closer. Safe to call multiple
// times and on a nil receiver.
func (s *AsyncRecordSink) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		close(s.ch)
		s.mu.Unlock()
		<-s.done
	})
}

func (s *AsyncRecordSink) drop(reason string) {
	if s.onDrop != nil {
		s.onDrop(reason)
	}
}

func (s *AsyncRecordSink) dropN(reason string, n int) {
	if s.onDrop == nil || n <= 0 {
		return
	}
	for i := 0; i < n; i++ {
		s.onDrop(reason)
	}
}

func (s *AsyncRecordSink) drain(w io.Writer, closer io.Closer) {
	defer close(s.done)
	bw := bufio.NewWriterSize(w, sinkWriteBufferBytes)
	var lineBuf bytes.Buffer
	enc := json.NewEncoder(&lineBuf)
	enc.SetEscapeHTML(false)
	bufferedRecords := 0

	for rec := range s.ch {
		lineBuf.Reset()
		if err := enc.Encode(&rec); err != nil {
			// Encoding happens in memory before touching bw, so earlier buffered
			// records stay intact and no Reset is needed.
			s.drop(dropReasonWriteError)
			s.logWriteErr(err, "failed to encode performance record")
			continue
		}
		// Flush before crossing bufio.Writer's buffer capacity so bufferedRecords
		// only tracks records still uncommitted in bw, and JSONL lines are not
		// split across underlying writes at flush boundaries.
		if bufferedRecords > 0 && lineBuf.Len() > bw.Available() {
			if err := bw.Flush(); err != nil {
				s.dropN(dropReasonWriteError, bufferedRecords)
				s.logWriteErr(err, "failed to flush performance record sink")
				bw.Reset(w)
			}
			bufferedRecords = 0
		}
		if _, err := bw.Write(lineBuf.Bytes()); err != nil {
			// Count the failed record plus any earlier unflushed records discarded by Reset.
			s.dropN(dropReasonWriteError, bufferedRecords+1)
			s.logWriteErr(err, "failed to write performance record")
			bw.Reset(w)
			bufferedRecords = 0
			continue
		}
		if bw.Buffered() > 0 {
			bufferedRecords++
		}
		if len(s.ch) == 0 && bufferedRecords > 0 {
			if err := bw.Flush(); err != nil {
				s.dropN(dropReasonWriteError, bufferedRecords)
				s.logWriteErr(err, "failed to flush performance record sink")
				bw.Reset(w)
			}
			bufferedRecords = 0
		}
	}
	if bufferedRecords > 0 {
		if err := bw.Flush(); err != nil {
			s.dropN(dropReasonWriteError, bufferedRecords)
			s.logWriteErr(err, "failed to flush performance record sink on close")
			bw.Reset(w)
		}
	}
	if closer != nil {
		if err := closer.Close(); err != nil {
			klog.ErrorS(err, "failed to close performance record sink")
		}
	}
}

func (s *AsyncRecordSink) logWriteErr(err error, msg string) {
	n := s.errCount.Add(1)
	if n == 1 || n%1000 == 0 {
		klog.ErrorS(err, msg, "errorCount", n)
	}
}

// openJSONLSink opens an AsyncRecordSink targeting path ("stdout", "-",
// "stderr", or a filesystem path). Empty path returns (nil, nil).
func openJSONLSink(path string, bufferSize int, onDrop func(reason string)) (*AsyncRecordSink, error) {
	switch path {
	case "":
		return nil, nil
	case "stdout", "-":
		return NewAsyncRecordSink(os.Stdout, nil, bufferSize, onDrop), nil
	case "stderr":
		return NewAsyncRecordSink(os.Stderr, nil, bufferSize, onDrop), nil
	default:
		if dir := filepath.Dir(path); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		return NewAsyncRecordSink(f, f, bufferSize, onDrop), nil
	}
}
