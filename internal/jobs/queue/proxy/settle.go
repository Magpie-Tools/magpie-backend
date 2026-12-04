package proxyqueue

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"maglane/internal/domain"

	"github.com/redis/go-redis/v9"
)

const (
	// settleTimeout bounds each socket write and each read of the settling
	// commands, even when the Redis URL disables both timeouts.
	settleTimeout         = 5 * time.Second
	settlePipelineMaxOps  = 500
	settlePipelineMaxByte = 1 << 20
	jsonWhitespace        = " \t\n\r"
)

// Claim is what settling a claimed route needs of it, without its decoded
// owners and the worker that claimed it.
type Claim struct {
	ProxyID uint64
	// Payload is the stored payload as the claim read it.
	Payload  string
	member   string
	queueKey string
	scoreMS  int64
}

// ClaimOf returns the claim of a dequeued route. It is false for a route
// without a lease, which nothing can settle.
func ClaimOf(proxy domain.Proxy) (Claim, bool) {
	if proxy.QueueLease == nil || len(proxy.Hash) == 0 {
		return Claim{}, false
	}
	return Claim{
		ProxyID: proxy.ID, Payload: proxy.QueueLease.Payload, member: string(proxy.Hash),
		queueKey: proxy.QueueLease.QueueKey, scoreMS: proxy.QueueLease.ScoreMS,
	}, true
}

// MarkedClaim is a claim whose stored payload carries a mark of its own.
type MarkedClaim struct {
	Claim
	marked string
}

// ClaimMarker hands out marks, each once. A mark is 128 bits: a number drawn
// when the marker is constructed, which tells processes apart, and a counter.
type ClaimMarker struct {
	process uint64
	issued  atomic.Uint64
}

// NewClaimMarker draws the process's number, the only random draw it makes.
func NewClaimMarker() *ClaimMarker {
	var raw [8]byte
	// rand.Read never returns an error.
	_, _ = rand.Read(raw[:])
	return &ClaimMarker{process: binary.BigEndian.Uint64(raw[:])}
}

// next returns a fresh mark: 64 characters of JSON whitespace, two bits each.
func (m *ClaimMarker) next() string {
	var mark [64]byte
	for half, bits := range [2]uint64{m.process, m.issued.Add(1)} {
		for i := range 32 {
			mark[half*32+i] = jsonWhitespace[bits>>(2*i)&3]
		}
	}
	return string(mark[:])
}

// MarkClaims marks the stored payloads of claims and returns the claims it
// marked. A claim that is missing lost its lease, had its payload replaced, or
// got no certain answer; its lease is left to expire. The error is the first
// uncertain answer's.
//
// Read the routes' ownership after this. A publication that commits before that
// read is seen by it. A later one replaces the marked bytes, so settling refuses.
func (rpq *RedisProxyQueue) MarkClaims(ctx context.Context, marker *ClaimMarker, claims []Claim) ([]MarkedClaim, error) {
	calls := make([]scriptCall, len(claims))
	marked := make([]MarkedClaim, len(claims))
	for i, claim := range claims {
		mark := marker.next()
		marked[i] = MarkedClaim{Claim: claim, marked: strings.TrimRight(claim.Payload, jsonWhitespace) + mark}
		calls[i] = scriptCall{
			keys: []string{claim.queueKey, proxyKeyPrefix + claim.member},
			args: []any{claim.member, claim.scoreMS, claim.Payload, mark},
			size: len(claim.Payload),
		}
	}
	applied, err := rpq.runOnce(ctx, markScript, calls)
	kept := marked[:0]
	for i, ok := range applied {
		if ok {
			kept = append(kept, marked[i])
		}
	}
	return kept, err
}

// Settlement is what becomes of a marked claim. An empty Payload removes the
// route; otherwise the payload is replaced and the lease is left alone.
type Settlement struct {
	Claim   MarkedClaim
	Payload string
}

// SettleClaims applies settlements, each only if its claim still has its lease
// and its marked payload. A refused one needs nothing more: its lease expires.
// The error is the first uncertain answer's.
func (rpq *RedisProxyQueue) SettleClaims(ctx context.Context, settlements []Settlement) error {
	calls := make([]scriptCall, len(settlements))
	for i, settlement := range settlements {
		claim := settlement.Claim
		calls[i] = scriptCall{
			keys: []string{proxyKeyPrefix + claim.member, claim.queueKey, legacyQueueKey},
			args: []any{claim.member, claim.scoreMS, claim.marked, settlement.Payload},
			size: len(claim.marked) + len(settlement.Payload),
		}
	}
	_, err := rpq.runOnce(ctx, settleScript, calls)
	return err
}

// PayloadForOwners returns the claim's payload with owners as its owner list,
// or "" if it already lists exactly them. owners must not be empty or repeat an
// ID. Credentials are carried over as stored, without the cipher.
func (c Claim) PayloadForOwners(owners []uint) (string, error) {
	var payload queuedProxy
	if err := json.Unmarshal([]byte(c.Payload), &payload); err != nil {
		return "", err
	}
	queued := make(map[uint]struct{}, len(owners))
	for _, id := range payload.ownerIDs() {
		if id != 0 {
			queued[id] = struct{}{}
		}
	}
	same := len(queued) == len(owners)
	for i := 0; same && i < len(owners); i++ {
		_, same = queued[owners[i]]
	}
	if same {
		return "", nil
	}
	payload.WorkspaceIDs, payload.UserIDs, payload.Users = owners, nil, nil
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

type scriptCall struct {
	keys []string
	args []any
	size int
}

// sentOnce is a command that go-redis never resends. It resends a failed
// pipeline by default, and a second run of a settling script could act on a
// later claim.
type sentOnce struct{ *redis.Cmd }

func (sentOnce) NoRetry() bool { return true }

// runOnce runs a script for each call, in bounded pipelines, at most once each.
// It reports the calls the script applied; a call without a certain answer
// counts as not applied. Only a call Redis answered with NOSCRIPT is sent again,
// because that answer proves the script did not run.
func (rpq *RedisProxyQueue) runOnce(ctx context.Context, script *redis.Script, calls []scriptCall) ([]bool, error) {
	applied := make([]bool, len(calls))
	if len(calls) == 0 {
		return applied, nil
	}
	client, err := rpq.clientOrErr()
	if err != nil {
		return applied, err
	}
	// The view shares the client's connection pool, so closing it would close the
	// client. It does not run the client's hooks.
	view := client.WithTimeout(settleTimeout)

	var firstErr error
	send := func(indexes []int, again bool) (missing []int) {
		pipe := view.Pipeline()
		replies := make([]*redis.Cmd, len(indexes))
		for n, index := range indexes {
			call := calls[index]
			args := make([]any, 0, 3+len(call.keys)+len(call.args))
			args = append(args, "evalsha", script.Hash(), len(call.keys))
			for _, key := range call.keys {
				args = append(args, key)
			}
			replies[n] = redis.NewCmd(ctx, append(args, call.args...)...)
			_ = pipe.Process(ctx, sentOnce{replies[n]})
		}
		// Each reply carries its own error.
		_, _ = pipe.Exec(ctx)
		for n, reply := range replies {
			result, err := reply.Int64()
			switch {
			case err == nil:
				applied[indexes[n]] = result == 1
			case !again && redis.HasErrorPrefix(err, "NOSCRIPT"):
				missing = append(missing, indexes[n])
			case firstErr == nil:
				firstErr = err
			}
		}
		return missing
	}

	for start := 0; start < len(calls) && ctx.Err() == nil; {
		end := pipelineEnd(calls, start)
		indexes := make([]int, 0, end-start)
		for ; start < end; start++ {
			indexes = append(indexes, start)
		}
		missing := send(indexes, false)
		if len(missing) == 0 {
			continue
		}
		// Loading a script changes no data, so this one may be resent.
		if err := script.Load(ctx, view).Err(); err != nil {
			firstErr = errors.Join(firstErr, err)
			continue
		}
		send(missing, true)
	}
	if firstErr == nil {
		firstErr = ctx.Err()
	}
	return applied, firstErr
}

// pipelineEnd returns the end of the pipeline that starts at a call: at most
// 500 calls and 1 MiB, but always one call.
func pipelineEnd(calls []scriptCall, start int) int {
	end, size := start, 0
	for end < len(calls) && end-start < settlePipelineMaxOps {
		size += calls[end].size
		if end > start && size > settlePipelineMaxByte {
			break
		}
		end++
	}
	return end
}
