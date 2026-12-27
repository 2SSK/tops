package helper

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/2SSK/tops/internal/wire"
)

// Exit codes of tops node <op>
const (
	ExitOK         = 0 // the response says ok
	ExitNotOK      = 1 // the response says why not
	ExitBadRequest = 2 // the request did not decode, or helper is not root
)

const (
	codeNotRoot    = "helper.not_root"
	codeBadRequest = "helper.bad_request"
	codeFailed     = "helper.failed"
)

// Env is what Run needs from the process. cmd/tops passes the real ones; tests fake them.
type Env struct {
	Host    Host
	Root    bool   // effective UID 0
	Version string // tops' own version, reported by hello
	Exe     string // this binary, whose sha256 hello reports
	Stdin   io.Reader
	Stdout  io.Writer
	Log     *slog.Logger
}

// handler runs one op on its request and returns its result.
type handler func(ctx context.Context, env Env, req wire.Request) (any, error)

var handlers = map[wire.Op]handler{
	wire.OpHello:    hello,
	wire.OpFacts:    facts,
	wire.OpStage:    stage,
	wire.OpValidate: validate,
	wire.OpSchema:   schema,
	wire.OpLock:     lock,
	wire.OpWrite:    writeFiles,
	wire.OpRestore:  restore,
	wire.OpService:  service,
	wire.OpHistory:  history,
	wire.OpTop:      top,
	wire.OpJournal:  journal,
}

// Run executes one op: it reads one request from stdin, writes one response to stdout,
// logs one record, and returns the process's exit code.
func Run(ctx context.Context, op wire.Op, env Env) int {
	if !env.Root {
		return env.reply(op, "", nil, &wire.Error{Code: codeNotRoot, Message: "tops node must run as root, through sudo"})
	}

	var req wire.Request
	if err := decodeStrict(env.Stdin, &req); err != nil {
		return env.reply(op, "", nil, badRequest("request", err))
	}
	handle, ok := handlers[op]
	if !ok {
		return env.reply(op, req.RunID, nil, badRequest("op", fmt.Errorf("unknown op %q", op)))
	}

	if limit := wire.Timeout(op); limit > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, limit)
		defer cancel()
	}

	result, err := handle(ctx, env, req)
	if err != nil {
		var we *wire.Error
		if !errors.As(err, &we) {
			we = &wire.Error{Code: codeFailed, Message: err.Error()}
		}
		return env.reply(op, req.RunID, nil, we)
	}
	return env.reply(op, req.RunID, result, nil)
}

func hello(_ context.Context, env Env, req wire.Request) (any, error) {
	if err := decodeArgs(req.Args, &struct{}{}); err != nil {
		return nil, err
	}
	h, err := env.Host.Hello(env.Version)
	if err != nil {
		return nil, err
	}
	if h.SHA256, err = fileSHA256(env.Exe); err != nil {
		return nil, err
	}
	return h, nil
}

func facts(ctx context.Context, env Env, req wire.Request) (any, error) {
	var a wire.FactsArgs
	if err := decodeArgs(req.Args, &a); err != nil {
		return nil, err
	}
	for path := range a.Want {
		if err := checkPath(path); err != nil {
			return nil, err
		}
	}
	for _, dir := range a.Dirs {
		if err := checkPath(dir); err != nil {
			return nil, err
		}
	}
	return env.Host.Facts(ctx, a)
}

func stage(ctx context.Context, env Env, req wire.Request) (any, error) {
	var s wire.Stage
	if err := decodeArgs(req.Args, &s); err != nil {
		return nil, err
	}
	if err := checkStage(s); err != nil {
		return nil, badRequest("args", err)
	}
	unlock, err := env.Host.Fence(ctx, req.RunID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return env.Host.Stage(ctx, s)
}

func validate(ctx context.Context, env Env, req wire.Request) (any, error) {
	var v wire.Validate
	if err := decodeArgs(req.Args, &v); err != nil {
		return nil, err
	}
	if err := checkValidate(req.RunID, v); err != nil {
		return nil, badRequest("args", err)
	}
	return env.Host.Validate(ctx, req.RunID, v)
}

func schema(ctx context.Context, env Env, req wire.Request) (any, error) {
	var s wire.Schema
	if err := decodeArgs(req.Args, &s); err != nil {
		return nil, err
	}
	if err := checkSchema(s); err != nil {
		return nil, badRequest("args", err)
	}
	unlock, err := env.Host.Fence(ctx, req.RunID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return struct{}{}, env.Host.Schema(ctx, s)
}

func lock(ctx context.Context, env Env, req wire.Request) (any, error) {
	var l wire.Lock
	if err := decodeArgs(req.Args, &l); err != nil {
		return nil, err
	}
	l.Lease.RunID, l.Lease.ApplyID = req.RunID, req.ApplyID // the fencing token is the request's
	if err := checkLock(l); err != nil {
		return nil, badRequest("args", err)
	}
	return env.Host.Lock(ctx, l)
}

func writeFiles(ctx context.Context, env Env, req wire.Request) (any, error) {
	var w wire.Write
	if err := decodeArgs(req.Args, &w); err != nil {
		return nil, err
	}
	if err := checkWrite(req.ApplyID, w); err != nil {
		return nil, badRequest("args", err)
	}
	unlock, err := env.Host.Fence(ctx, req.RunID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return env.Host.Write(req.ApplyID, w)
}

func restore(ctx context.Context, env Env, req wire.Request) (any, error) {
	var r wire.Restore
	if err := decodeArgs(req.Args, &r); err != nil {
		return nil, err
	}
	if err := checkRestore(req.ApplyID, r); err != nil {
		return nil, badRequest("args", err)
	}
	unlock, err := env.Host.Fence(ctx, req.RunID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return env.Host.Restore(req.ApplyID, r)
}

func service(ctx context.Context, env Env, req wire.Request) (any, error) {
	var s wire.Service
	if err := decodeArgs(req.Args, &s); err != nil {
		return nil, err
	}
	if err := checkService(req.ApplyID, s); err != nil {
		return nil, badRequest("args", err)
	}
	unlock, err := env.Host.Fence(ctx, req.RunID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return env.Host.Service(ctx, req.ApplyID, s)
}

func history(ctx context.Context, env Env, req wire.Request) (any, error) {
	var a wire.HistoryArgs
	if err := decodeArgs(req.Args, &a); err != nil {
		return nil, err
	}
	if a.Record != nil {
		a.Record.RunID, a.Record.ApplyID = req.RunID, req.ApplyID // the record is the request's run's
	}
	if err := checkHistory(a); err != nil {
		return nil, badRequest("args", err)
	}
	if a.Action == wire.HistoryList {
		return env.Host.ListHistory(cmp.Or(a.Limit, defaultListed))
	}
	unlock, err := env.Host.Fence(ctx, req.RunID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return struct{}{}, env.Host.AppendHistory(*a.Record)
}

// checkPath refuses a path that is not absolute and clean: the helper runs as root, so
// "../" must never reach the filesystem.
func checkPath(p string) error {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return badRequest("args", fmt.Errorf("path %q is not absolute and clean", p))
	}
	return nil
}

// fileSHA256 returns the hex sha256 of a file's content.
func fileSHA256(name string) (string, error) {
	f, err := os.Open(filepath.Clean(name))
	if err != nil {
		return "", fmt.Errorf("hash own binary: %w", err)
	}
	defer func() { _ = f.Close() }() // read-only: a close error loses nothing
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", fmt.Errorf("hash own binary: %w", err)
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// reply writes the response and the log record, and returns the exit code for them.
func (env Env) reply(op wire.Op, runID string, result any, opErr *wire.Error) int {
	resp := wire.Response{OK: opErr == nil, Error: opErr}
	if opErr == nil {
		b, err := json.Marshal(result)
		if err != nil {
			return env.reply(op, runID, nil, &wire.Error{Code: codeFailed, Message: "encode result: " + err.Error()})
		}
		resp.Result = b
	}
	if err := json.NewEncoder(env.Stdout).Encode(resp); err != nil {
		env.Log.Error("write response", "op", op, "run_id", runID, "err", err)
	}

	switch {
	case opErr == nil:
		env.Log.Info("op done", "op", op, "run_id", runID, "result", "ok")
		return ExitOK
	case opErr.Code == codeNotRoot || opErr.Code == codeBadRequest:
		env.Log.Error("op refused", "op", op, "run_id", runID, "code", opErr.Code, "message", opErr.Message)
		return ExitBadRequest
	default:
		env.Log.Error("op failed", "op", op, "run_id", runID, "code", opErr.Code, "message", opErr.Message)
		return ExitNotOK
	}
}

// emit writes one event of a streaming op on stdout, before its response.
func (env Env) emit(kind string, data any) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return json.NewEncoder(env.Stdout).Encode(wire.Event{Kind: kind, Data: b})
}

func badRequest(what string, err error) *wire.Error {
	return &wire.Error{Code: codeBadRequest, Message: what + ": " + err.Error()}
}

// decodeStrict decodes one JSON value and refuses fields the type does not have, so a
// typo in a request is an error rather than a silent default.
func decodeStrict(r io.Reader, v any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}

// decodeArgs decodes an op's args strictly. Missing arsg are the same as {}.
func decodeArgs(args json.RawMessage, v any) error {
	if len(args) == 0 || bytes.Equal(args, []byte("null")) {
		return nil
	}
	if err := decodeStrict(bytes.NewReader(args), v); err != nil {
		return badRequest("args", err)
	}
	return nil
}

func top(ctx context.Context, env Env, req wire.Request) (any, error) {
	var a wire.TopArgs
	if err := decodeArgs(req.Args, &a); err != nil {
		return nil, err
	}
	if err := checkTop(a); err != nil {
		return nil, badRequest("args", err)
	}
	return env.Host.Top(ctx, a)
}

func journal(ctx context.Context, env Env, req wire.Request) (any, error) {
	var a wire.JournalArgs
	if err := decodeArgs(req.Args, &a); err != nil {
		return nil, err
	}
	if err := checkJournal(a); err != nil {
		return nil, badRequest("args", err)
	}
	return env.Host.Journal(ctx, a, env.Stdin, func(e wire.JournalEntry) error { return env.emit(wire.EventJournal, e) })
}
