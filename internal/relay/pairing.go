// Package relay shows a streambox server to the TVs on another network,
// such as a friend's flat, through a VPN that only this machine has. It
// announces the server over SSDP there, forwards the TVs' requests to the
// server, serves videos from a read-ahead cache on disk, answers the TVs'
// event subscriptions, and drives the TVs for Play on TV.
package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Pairing is what pairing with a server gives a relay. It is kept in
// relay.json in the user's config directory.
type Pairing struct {
	// Server is the server's address over the VPN, such as
	// http://10.8.0.1:8080.
	Server string `json:"server"`
	ID     string `json:"id"`
	Token  string `json:"token"`
	// Name is the server's name, for messages.
	Name string `json:"name"`
	// RelayName is the name given when pairing: the TVs see
	// "<server> (via <RelayName>)".
	RelayName string `json:"relay_name,omitempty"`
}

// ErrNotPaired means there is no pairing, or the server no longer accepts
// it: the relay must be paired again from the server's Away page.
var ErrNotPaired = errors.New("this relay is not paired with the server, or the server disconnected it: pair it again from the server's Away page")

// PairingPath returns where the pairing is kept:
// streambox/relay.json in the user's config directory.
func PairingPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("find the config directory: %w", err)
	}
	return filepath.Join(dir, "streambox", "relay.json"), nil
}

// LoadPairing reads a pairing saved by Save. A missing file gives
// ErrNotPaired.
func LoadPairing(path string) (Pairing, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Pairing{}, ErrNotPaired
	}
	if err != nil {
		return Pairing{}, err
	}
	var pairing Pairing
	if err := json.Unmarshal(data, &pairing); err != nil {
		return Pairing{}, fmt.Errorf("read %s: %w", path, err)
	}
	if pairing.Server == "" || pairing.ID == "" || pairing.Token == "" {
		return Pairing{}, ErrNotPaired
	}
	return pairing, nil
}

// Save writes the pairing, readable by the user only: the token lets
// anyone who has it browse the server.
func (p Pairing) Save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// pairHeader marks a pairing request from a relay, not a web page; with
// it a device on the server's home network pairs without a code.
const pairHeader = "X-StreamBox-Pair"

// ParsePairLink splits the Away page's link
// (http://10.8.0.1:8080/relay/pair?code=ABCD-EFGH) into the server's
// address and the code. A bare code needs server.
func ParsePairLink(link, server string) (base, code string, err error) {
	link = strings.TrimSpace(link)
	if strings.Contains(link, "://") {
		u, err := url.Parse(link)
		if err != nil || u.Host == "" {
			return "", "", fmt.Errorf("%q is not a pairing link", link)
		}
		code = u.Query().Get("code")
		if code == "" {
			return "", "", fmt.Errorf("the link %q has no pairing code", link)
		}
		if server == "" {
			server = u.Scheme + "://" + u.Host
		}
		link = code
	}
	if server == "" {
		return "", "", errors.New("give the server's address with --server, such as http://10.8.0.1:8080, or paste the whole link from the Away page")
	}
	base, err = ServerURL(server)
	return base, link, err
}

// ServerURL turns a server address such as 10.8.0.1:8080 into its URL,
// http://10.8.0.1:8080.
func ServerURL(server string) (string, error) {
	server = strings.TrimSpace(server)
	if !strings.Contains(server, "://") {
		server = "http://" + server
	}
	u, err := url.Parse(server)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("%q is not a server address such as http://10.8.0.1:8080", server)
	}
	return u.Scheme + "://" + u.Host, nil
}

// Pair exchanges a pairing code from the server's Away page for a token.
// On the server's home network the code may be empty. name is how the
// TVs will see this relay: "<server> (via <name>)".
func Pair(ctx context.Context, client *http.Client, server, code, name string) (Pairing, error) {
	if client == nil {
		client = http.DefaultClient
	}
	body, err := json.Marshal(map[string]string{"code": code, "name": name})
	if err != nil {
		return Pairing{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server+"/relay/pair", bytes.NewReader(body))
	if err != nil {
		return Pairing{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(pairHeader, "1")
	resp, err := client.Do(req)
	if err != nil {
		return Pairing{}, fmt.Errorf("reach %s: %w (is the VPN connected?)", server, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return Pairing{}, fmt.Errorf("the server refused: %s", strings.TrimSpace(string(message)))
	}
	var reply struct {
		ID    string `json:"id"`
		Token string `json:"token"`
		Name  string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&reply); err != nil || reply.ID == "" || reply.Token == "" {
		return Pairing{}, fmt.Errorf("the server's answer is not a pairing: %v", err)
	}
	return Pairing{Server: server, ID: reply.ID, Token: reply.Token, Name: reply.Name, RelayName: name}, nil
}
