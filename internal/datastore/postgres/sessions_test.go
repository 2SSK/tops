package postgres

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
)

// TestSessionsUnreachable: the store, the user and the tunnel's error; never the password.
func TestSessionsUnreachable(t *testing.T) {
	c := lab()
	c.Dial = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("cannot reach 10.80.0.20:5432 on vps-01")
	}
	_, err := Sessions(t.Context(), c)
	if err == nil || !strings.Contains(err.Error(), "connect to 10.80.0.20:5432 as temporal") ||
		!strings.Contains(err.Error(), "cannot reach 10.80.0.20:5432 on vps-01") || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("err = %v", err)
	}
}
