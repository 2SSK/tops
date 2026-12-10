package cli

import (
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/remote"
	"github.com/2SSK/tops/internal/wire"
	"github.com/spf13/cobra"
)

// connected is every node of an environment, connected with its helper in place; with
// connectEach, nil where a node could not be reached.
type connected struct {
	dialer *remote.Dialer
	nodes  []*remote.Node // in spec order
}

// Close closes every node's connection, then the dialer's agent connection.
func (c *connected) Close() {
	for _, n := range c.nodes {
		if n != nil {
			_ = n.Close()
		}
	}
	_ = c.dialer.Close()
}

// connect reaches every node of env with the spec's ssh settings (TRD "Connect"), as a new
// run. Close the result when the command is done.
func connect(cmd *cobra.Command, opts *Options, env *fleet.Env) (*connected, error) {
	return connectAs(cmd, opts, env, newRequest(opts, time.Now()))
}

// connectAs is connect as the run req starts: ever op on every node carries its ids.
func connectAs(cmd *cobra.Command, opts *Options, env *fleet.Env, req wire.Request) (*connected, error) {
	d, err := newDialer(cmd, opts, env)
	if err != nil {
		return nil, err
	}
	nodes, err := d.ConnectAll(cmd.Context(), targets(env), req)
	if err != nil {
		_ = d.Close()
		return nil, err
	}
	return &connected{dialer: d, nodes: nodes}, nil
}

// connectEach reaches every node of env it can, as a new run: a node that cannot be reached
// is nil in the result, and its error at its index in errs. Close the result when done.
func connectEach(cmd *cobra.Command, opts *Options, env *fleet.Env) (c *connected, errs []error, err error) {
	d, err := newDialer(cmd, opts, env)
	if err != nil {
		return nil, nil, err
	}
	nodes, errs := d.ConnectEach(cmd.Context(), targets(env), newRequest(opts, time.Now()))
	return &connected{dialer: d, nodes: nodes}, errs, nil
}

// targets is env's nodes as the dialer reaches them,  in spec order.
func targets(env *fleet.Env) []remote.Target {
	targets := make([]remote.Target, len(env.Cluster.Nodes))
	for i, n := range env.Cluster.Nodes {
		targets[i] = remote.Target{Name: n.Name, Address: n.Address}
	}
	return targets
}

// newDialer is the dialer of env's ssh settings (TRD "Connect"). Close it when done
func newDialer(cmd *cobra.Command, opts *Options, env *fleet.Env) (*remote.Dialer, error) {
	s := env.Cluster.SSH
	return remote.NewDialer(cmd.Context(), remote.Config{
		User:       s.User,
		Port:       s.Port,
		Key:        s.Key,
		KnownHosts: s.KnownHosts,
		AuthSock:   opts.Getenv("SSH_AUTH_SOCK"),
		Passphrase: opts.Passphrase,
		Version:    Version,
		Cache:      cacheDir(opts),
		Log:        debugLog(cmd.ErrOrStderr(), opts),
	})
}

// cacheDir is where downloaded helpers live: ${XDG_CACHE_HOME:-~/.cache}/tops on every OS
// (backend schema "Files on the workstation"), so a Mac and Linux use the same path.
func cacheDir(opts *Options) string {
	base := opts.Getenv("XDG_CACHE_HOME")
	if base == "" {
		base = filepath.Join(opts.Getenv("HOME"), ".cache")
	}
	return filepath.Join(base, "tops")
}

// debugLog is the --debug logger: slog text records on stderr, or none.
func debugLog(w io.Writer, opts *Options) *slog.Logger {
	if !opts.Debug {
		return slog.New(slog.DiscardHandler)
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// newRequest starts the envelope every helper call of this run carries: the run id, and who
// ran it, for the node's logs and history.
func newRequest(opts *Options, now time.Time) wire.Request {
	host, err := os.Hostname()
	if err != nil {
		host = "unknown"
	}
	return wire.Request{RunID: newRunID(now), By: opts.Getenv("USER") + "@" + host}
}

// newRunID names a run "r-20261023T153012Z-9c1e": its UTC start, then 4 random hex digits so
// two runs in the same second differ.
func newRunID(now time.Time) string {
	var b [2]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails
	return "r-" + now.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(b[:])
}
