// Command ilnmors-mcp-healthcheck is a standalone, local-only container probe.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/ilnmors/ilnmors-mcp/internal/config"
)

const maxBodyBytes = 4096
const requestTimeout = 2 * time.Second

func healthy(client *http.Client, port int) bool {
	if port < 1 || port > 65535 {
		return false
	}
	response, err := client.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/healthz")
	if err != nil {
		return false
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.ContentLength > maxBodyBytes {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBodyBytes+1))
	if err != nil || len(body) > maxBodyBytes || !utf8.Valid(body) {
		return false
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(body, &payload) != nil || payload == nil {
		return false
	}
	var status string
	return json.Unmarshal(payload["status"], &status) == nil && status == "ok"
}

func run(stderr io.Writer) int {
	cfg, err := config.LoadConfig("")
	if err == nil {
		// Do not send this local probe through environment-configured proxies.
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = nil
		defer transport.CloseIdleConnections()
		client := &http.Client{
			Transport: transport,
			Timeout:   requestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		if healthy(client, cfg.Server.Port) && (cfg.Server.UIPort == nil || healthy(client, *cfg.Server.UIPort)) {
			return 0
		}
	}
	// Never disclose configuration, URLs, response bodies or underlying errors.
	fmt.Fprintln(stderr, "MCP healthcheck failed")
	return 1
}

func main() { os.Exit(run(os.Stderr)) }
