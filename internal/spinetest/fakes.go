package spinetest

import (
	"context"
	"errors"
	"sync"

	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/source"
)

// LoadCall records one LoadMessages invocation on FakeSource.
type LoadCall struct {
	Key        string
	AfterMsgID int64
	FromSeq    int64
}

// FakeSource is a thread-safe in-memory source.Reader for compiler and CLI tests.
type FakeSource struct {
	Mu                sync.Mutex
	ID                string
	Candidates        []source.SessionCandidate
	Messages          map[string][]source.RawMessage // key: nodeID+"/"+sessionKey, nodeName+"/"+sessionKey, or sessionKey
	RevByKey          map[string]int64
	ErrByKey          map[string]error
	Forgotten         []source.ForgottenRef
	ScanForgottenErr  error
	ScanCandidatesErr error
	LoadLog           []LoadCall
}

// NewFakeSource returns an initialized FakeSource with SourceID "h8c".
func NewFakeSource() *FakeSource {
	return &FakeSource{
		ID:       "h8c",
		Messages: make(map[string][]source.RawMessage),
		RevByKey: make(map[string]int64),
		ErrByKey: make(map[string]error),
	}
}

func (f *FakeSource) SourceID() string { return f.ID }

func (f *FakeSource) ScanCandidates(ctx context.Context, sinceUnixMs int64) ([]source.SessionCandidate, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.ScanCandidatesErr != nil {
		return nil, f.ScanCandidatesErr
	}
	var out []source.SessionCandidate
	for _, c := range f.Candidates {
		if sinceUnixMs > 0 && c.UpdatedAtMs < sinceUnixMs {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

func (f *FakeSource) LoadMessages(ctx context.Context, ref source.SessionRef, afterMsgID int64, fromSeq int64) (source.MessageBatch, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.LoadLog = append(f.LoadLog, LoadCall{Key: ref.SessionKey, AfterMsgID: afterMsgID, FromSeq: fromSeq})

	lookupKeys := []string{ref.NodeID + "/" + ref.SessionKey, ref.NodeName + "/" + ref.SessionKey, ref.SessionKey}
	for _, k := range lookupKeys {
		if err, ok := f.ErrByKey[k]; ok {
			return source.MessageBatch{Unavailable: errors.Is(err, source.ErrSessionUnavailable)}, err
		}
	}
	var all []source.RawMessage
	var found bool
	var rev int64 = 1
	for _, k := range lookupKeys {
		if msgs, ok := f.Messages[k]; ok {
			all = msgs
			found = true
			if r, ok := f.RevByKey[k]; ok {
				rev = r
			}
			break
		}
	}
	if !found {
		return source.MessageBatch{Unavailable: true, UnavailableStatus: 404}, source.ErrSessionUnavailable
	}

	var filtered []source.RawMessage
	for _, m := range all {
		if afterMsgID > 0 && m.ID <= afterMsgID {
			continue
		}
		if fromSeq > 0 && m.Seq < fromSeq {
			continue
		}
		filtered = append(filtered, m)
	}
	return source.MessageBatch{Messages: filtered, Rev: rev}, nil
}

func (f *FakeSource) ScanForgotten(ctx context.Context) ([]source.ForgottenRef, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.ScanForgottenErr != nil {
		return nil, f.ScanForgottenErr
	}
	return append([]source.ForgottenRef(nil), f.Forgotten...), nil
}

// CountLoads returns how many times LoadMessages was called for sessionKey.
func (f *FakeSource) CountLoads(sessionKey string) int {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	n := 0
	for _, lc := range f.LoadLog {
		if lc.Key == sessionKey {
			n++
		}
	}
	return n
}

// AddSession registers or updates a SessionCandidate and stores its transcript messages under nodeID+"/"+sessionKey.
func (f *FakeSource) AddSession(nodeID, nodeName, sessionKey string, updatedAtMs int64, msgs ...source.RawMessage) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	key := sessionKey
	if nodeID != "" {
		key = nodeID + "/" + sessionKey
	}
	cp := append([]source.RawMessage(nil), msgs...)
	f.Messages[key] = cp
	for i, c := range f.Candidates {
		if c.Ref.NodeID == nodeID && c.Ref.SessionKey == sessionKey {
			f.Candidates[i].UpdatedAtMs = updatedAtMs
			f.Candidates[i].MessageCount = int64(len(cp))
			return
		}
	}
	f.Candidates = append(f.Candidates, source.SessionCandidate{
		Ref:          source.SessionRef{SourceID: f.ID, NodeID: nodeID, NodeName: nodeName, SessionKey: sessionKey},
		CreatedAtMs:  updatedAtMs,
		UpdatedAtMs:  updatedAtMs,
		MessageCount: int64(len(cp)),
	})
}

// FakeGenerator is a thread-safe in-memory llm.Generator recording every Request.
type FakeGenerator struct {
	Mu    sync.Mutex
	Calls []llm.Request
	Fn    func(req llm.Request) (llm.Response, error)
}

func (g *FakeGenerator) GenerateJSON(ctx context.Context, req llm.Request) (llm.Response, error) {
	g.Mu.Lock()
	g.Calls = append(g.Calls, req)
	fn := g.Fn
	g.Mu.Unlock()
	if fn == nil {
		return llm.Response{}, errors.New("spinetest.FakeGenerator: Fn is nil")
	}
	return fn(req)
}

// RecordedCalls returns a snapshot copy of all llm.Requests received so far.
func (g *FakeGenerator) RecordedCalls() []llm.Request {
	g.Mu.Lock()
	defer g.Mu.Unlock()
	return append([]llm.Request(nil), g.Calls...)
}
