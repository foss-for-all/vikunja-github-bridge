package httpapi

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"time"
)

// Check probes /healthz over HTTP. The container is distroless with no shell
// or curl, so the binary is its own healthcheck client (DEPLOY 4.3).
func Check(listen string) error {
	c := &http.Client{Timeout: 5 * time.Second}
	resp, err := c.Get("http://" + dialAddr(listen) + "/healthz")
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz returned %s", resp.Status)
	}
	var h health
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		return fmt.Errorf("decode healthz: %w", err)
	}
	if !h.OK {
		return fmt.Errorf("healthz reports not ok")
	}
	return nil
}

// dialAddr turns a wildcard listen address into one that can be dialed.
func dialAddr(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return listen
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}
