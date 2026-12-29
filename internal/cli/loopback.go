package cli

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
)

// dialFunc reaches an address from a node: remote.Client's DailContext.
type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// getLoopback is GET path from port on the node dial reaches, on its loopback: how tops reads
// the metrics and pprof ports, which only the node can. A status but 200 is an error with
// what the port said. Close the body when done.
func getLoopback(ctx context.Context, dial dialFunc, port int, path string) (*http.Response, error) {
	addr := "127.0.0.1:" + strconv.Itoa(port)
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) { return dial(ctx, network, addr) },
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s%s: %w", addr, path, err)
	}
	if resp.StatusCode != http.StatusOK {
		said, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		return nil, fmt.Errorf("GET %s%s: %s %s", addr, path, resp.Status, strings.TrimSpace(string(said)))
	}
	return resp, nil
}
