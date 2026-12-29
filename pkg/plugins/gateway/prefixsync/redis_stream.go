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

package prefixsync

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/vllm-project/aibrix/pkg/utils/prefixcacheindexer"
	"k8s.io/klog/v2"
)

const (
	streamKey         = "aibrix:{prefixcache}:updates"
	sourceField       = "src"
	payloadField      = "data"
	streamStart       = "0-0"
	readBlock         = 1 * time.Second // how long a read waits for new entries, and so may delay Stop
	readCount         = 64              // entries per read
	cursorCheckPeriod = 1 * time.Minute
	maxStreamEntries  = 4096 // about 128 MiB of payloads, plus Redis overhead
	entriesPerFlush   = 16
)

// redisStream has one cursor per gateway, owned by its read loop.
type redisStream struct {
	client    *redis.Client
	retention time.Duration
	cursor    string
	checked   time.Time
}

// New synchronizes the table using Redis Streams. Call it before routing starts.
func New(client *redis.Client, table *prefixcacheindexer.PrefixHashTable) *PrefixCacheSync {
	syncer := NewWithTransport(&redisStream{
		client:    client,
		retention: prefixcacheindexer.EvictionDuration(),
		cursor:    streamStart,
		checked:   time.Now(),
	}, table)
	syncer.historyLimit = maxStreamEntries
	return syncer
}

func (r *redisStream) Publish(ctx context.Context, source string, payloads [][]byte) error {
	minID := strconv.FormatInt(time.Now().Add(-r.retention).UnixMilli(), 10)
	pipe := r.client.Pipeline()
	for i, payload := range payloads {
		pipe.XAdd(ctx, &redis.XAddArgs{
			Stream: streamKey,
			MinID:  minID,
			Approx: true,
			Values: []any{sourceField, source, payloadField, payload},
		})
		if i == len(payloads)-1 || pipe.Len() == entriesPerFlush {
			// Each flush can be the last successful one, including on a partial failure.
			pipe.XTrimMaxLenApprox(ctx, streamKey, maxStreamEntries, 0)
			// Trimming happens on writes, so let the stream expire once they stop.
			pipe.PExpire(ctx, streamKey, r.retention)
			if _, err := pipe.Exec(ctx); err != nil {
				return fmt.Errorf("prefix cache XADD: %w", err)
			}
		}
	}
	return nil
}

func (r *redisStream) Read(ctx context.Context) ([]Message, error) {
	streams, err := r.client.XRead(ctx, &redis.XReadArgs{
		Streams: []string{streamKey, r.cursor},
		Count:   readCount,
		Block:   readBlock,
	}).Result()
	if errors.Is(err, redis.Nil) {
		if time.Since(r.checked) < cursorCheckPeriod {
			return nil, nil
		}
		return nil, r.checkCursor(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("prefix cache XREAD: %w", err)
	}
	var messages []Message
	for _, stream := range streams {
		for _, entry := range stream.Messages {
			source, _ := entry.Values[sourceField].(string)
			data, _ := entry.Values[payloadField].(string)
			messages = append(messages, Message{ID: entry.ID, Source: source, Payload: []byte(data)})
			r.cursor = entry.ID
		}
	}
	return messages, nil
}

// checkCursor starts over if the stream ends before the cursor. That happens when Redis lost its
// data and its clock is behind the previous server's; new entries would otherwise stay unread.
func (r *redisStream) checkCursor(ctx context.Context) error {
	last, err := r.client.XRevRangeN(ctx, streamKey, "+", "-", 1).Result()
	if err != nil {
		return fmt.Errorf("prefix cache XREVRANGE: %w", err)
	}
	r.checked = time.Now()
	if len(last) > 0 && idBefore(last[0].ID, r.cursor) {
		klog.InfoS("prefix cache sync stream was recreated, reading it from the start", "cursor", r.cursor, "last", last[0].ID)
		r.cursor = streamStart
	}
	return nil
}

// idBefore reports whether stream entry ID a, "<ms>-<sequence>", comes before b.
func idBefore(a, b string) bool {
	aMs, aSeq := splitID(a)
	bMs, bSeq := splitID(b)
	return aMs < bMs || aMs == bMs && aSeq < bSeq
}

func splitID(id string) (ms, seq uint64) {
	msPart, seqPart, _ := strings.Cut(id, "-")
	ms, _ = strconv.ParseUint(msPart, 10, 64)
	seq, _ = strconv.ParseUint(seqPart, 10, 64)
	return ms, seq
}
