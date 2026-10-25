// Package api is the client for the daemon's Unix-socket API.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/jasonxu/codex-automation-daemon/internal/daemon"
	"github.com/jasonxu/codex-automation-daemon/internal/paths"
)

type Client struct{ http *http.Client }

func New() *Client {
	sock := paths.Socket()
	return &Client{http: &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}},
	}}
}

func (c *Client) do(method, path string, out any) error {
	req, _ := http.NewRequest(method, "http://cad"+path, nil)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		return fmt.Errorf("%s", e.Error)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (c *Client) Status() (daemon.Status, error) {
	var s daemon.Status
	err := c.do("GET", "/status", &s)
	return s, err
}

// Running reports whether the daemon answers on its socket.
func (c *Client) Running() bool {
	_, err := c.Status()
	return err == nil
}

func (c *Client) Reload() error          { return c.do("POST", "/reload", nil) }
func (c *Client) RunNow(id string) error { return c.do("POST", "/run/"+id, nil) }
func (c *Client) Cancel(id string) (bool, error) {
	var r struct {
		Cancelled bool `json:"cancelled"`
	}
	err := c.do("POST", "/cancel/"+id, &r)
	return r.Cancelled, err
}

// ReloadQuietly pings the daemon after a file change; it is fine if it is down.
func ReloadQuietly() { _ = New().Reload() }
