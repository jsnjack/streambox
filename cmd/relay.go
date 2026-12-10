package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"streambox/internal/relay"
)

var relayCmd = &cobra.Command{
	Use:   "relay",
	Short: "Show a streambox server to the TVs on this network, through your VPN",
	Long: `Show a streambox server to the TVs on this network, such as a friend's
Wi-Fi, when only this machine has a VPN to the server's network.

The TVs see "<server> (via <name>)" in their media app and play from it.
Videos download ahead of the TV into a cache, so a slow or unstable VPN
does not stall playback. Pair once first: run "streambox relay pair" at home.`,
	Args: cobra.NoArgs,
	RunE: runRelay,
}

var relayPairCmd = &cobra.Command{
	Use:   "pair [link or code]",
	Short: "Pair with a server: at home on its own, elsewhere with the code on its Away page",
	Long: `Pair with a streambox server, once.

On the server's home network, run it without arguments: it finds the
server and pairs without a code. Over a VPN that ends on the server, give
the server's address with --server. From any other network, use the link
or the code on the server's Away page.`,
	Example: `  streambox relay pair
  streambox relay pair --server 10.8.0.1:8080
  streambox relay pair 'http://10.8.0.1:8080/relay/pair?code=ABCD-EFGH'
  streambox relay pair ABCD-EFGH --server 10.8.0.1:8080`,
	Args: cobra.MaximumNArgs(1),
	RunE: runRelayPair,
}

func init() {
	relayCmd.Flags().IntP("port", "p", 8080, "HTTP port the TVs connect to")
	relayCmd.Flags().StringP("iface", "i", "", "Network interface of the TVs' network (default: the one with the default route)")
	relayCmd.Flags().StringP("name", "n", "", "Name the TVs see after \"via\" (default: this machine's host name)")
	relayCmd.Flags().String("cache-dir", "", "Read-ahead cache directory (default: streambox/relay in the user cache directory)")
	relayCmd.Flags().String("cache-size", "16GB", "Most video the cache keeps, such as 16GB or 500MB; 0 sends videos straight through")
	relayPairCmd.Flags().String("server", "", "Server address, such as 10.8.0.1:8080: pairs without a code over a VPN that ends on the server, or with a bare code")
	relayPairCmd.Flags().StringP("name", "n", "", "Name the TVs see after \"via\" (default: this machine's host name)")
	relayCmd.AddCommand(relayPairCmd)
	rootCmd.AddCommand(relayCmd)
}

// relayName returns the --name flag, else the name given when pairing,
// else this machine's host name.
func relayName(cmd *cobra.Command, paired string) string {
	if name, _ := cmd.Flags().GetString("name"); strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name)
	}
	if paired != "" {
		return paired
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		return "laptop"
	}
	host, _, _ = strings.Cut(host, ".")
	return host
}

func runRelayPair(cmd *cobra.Command, args []string) error {
	cmd.SilenceUsage = true // the arguments parsed; what fails now is not their form
	cleanup := setupLogger(flagDebug)
	defer cleanup()
	server, _ := cmd.Flags().GetString("server")
	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()
	var base, code string
	var err error
	switch {
	case len(args) == 1:
		base, code, err = relay.ParsePairLink(args[0], server)
	case server != "":
		base, err = relay.ServerURL(server)
	default:
		base, err = findServer(ctx)
	}
	if err != nil {
		return err
	}
	pairing, err := relay.Pair(ctx, &http.Client{Timeout: 20 * time.Second}, base, code, relayName(cmd, ""))
	if err != nil {
		return err
	}
	path, err := relay.PairingPath()
	if err != nil {
		return err
	}
	if err := pairing.Save(path); err != nil {
		return fmt.Errorf("save the pairing: %w", err)
	}
	fmt.Printf("✓ Paired with %q at %s.\n  Start sharing on the TVs' network with: streambox relay\n", pairing.Name, pairing.Server)
	return nil
}

// findServer returns the one streambox server on this machine's networks,
// for pairing at home without an address or code.
func findServer(ctx context.Context) (string, error) {
	fmt.Println("Looking for a StreamBox server on this network…")
	found, err := relay.FindServers(ctx, nil)
	if err != nil {
		return "", err
	}
	switch len(found) {
	case 0:
		return "", errors.New("no StreamBox server answered on this network. At home, check that it runs; elsewhere, give its address with --server, or the link from its Away page")
	case 1:
		fmt.Printf("Found %q at %s.\n", found[0].Name, found[0].URL)
		return found[0].URL, nil
	}
	var list strings.Builder
	for _, server := range found {
		fmt.Fprintf(&list, "\n  %s  %s", server.URL, server.Name)
	}
	return "", fmt.Errorf("several StreamBox servers answered; choose one with --server:%s", list.String())
}

func runRelay(cmd *cobra.Command, _ []string) error {
	cmd.SilenceUsage = true // the arguments parsed; what fails now is not their form
	cleanup := setupLogger(flagDebug)
	defer cleanup()
	path, err := relay.PairingPath()
	if err != nil {
		return err
	}
	pairing, err := relay.LoadPairing(path)
	if errors.Is(err, relay.ErrNotPaired) {
		return errors.New("not paired yet: at home, run\n  streambox relay pair\nor, from elsewhere, the command on the server's Away page")
	}
	if err != nil {
		return err
	}
	port, _ := cmd.Flags().GetInt("port")
	iface, _ := cmd.Flags().GetString("iface")
	sizeText, _ := cmd.Flags().GetString("cache-size")
	size, err := parseSize(sizeText)
	if err != nil {
		return fmt.Errorf("--cache-size: %w", err)
	}
	cacheDir, _ := cmd.Flags().GetString("cache-dir")
	if size == 0 {
		cacheDir = ""
	} else if cacheDir == "" {
		dir, err := os.UserCacheDir()
		if err != nil {
			return fmt.Errorf("no cache directory: give one with --cache-dir: %w", err)
		}
		cacheDir = filepath.Join(dir, "streambox", "relay")
	}
	r, err := relay.New(relay.Config{
		Pairing: pairing, Name: relayName(cmd, pairing.RelayName), Version: Version,
		Port: port, Interface: iface, CacheDir: expandHome(cacheDir), CacheSize: size,
		Out: os.Stdout,
	})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := r.Run(ctx); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

// parseSize parses a size such as 16GB, 500MB, 2G or a number of bytes.
func parseSize(text string) (int64, error) {
	text = strings.ToUpper(strings.TrimSpace(text))
	units := []struct {
		suffix string
		size   int64
	}{{"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3}, {"T", 1 << 40}, {"G", 1 << 30}, {"M", 1 << 20}, {"K", 1 << 10}, {"B", 1}}
	multiplier := int64(1)
	for _, unit := range units {
		if number, ok := strings.CutSuffix(text, unit.suffix); ok {
			text, multiplier = strings.TrimSpace(number), unit.size
			break
		}
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || value < 0 {
		return 0, fmt.Errorf("%q is not a size such as 16GB", text)
	}
	return int64(value * float64(multiplier)), nil
}
