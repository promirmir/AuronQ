package auronq

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type NodeConfig struct {
	Listen        string
	Advertise     string
	Peers         []string
	PeerStorePath string
	LookupHost    func(context.Context, string) ([]string, error)
}

// LastPeerReport is a UI hint, never a trusted synchronization target.
func (n *Node) LastPeerReport() (uint64,time.Time,int) {
	n.reportMu.Lock()
	defer n.reportMu.Unlock()
	count:=0
	n.pmu.RLock()
	for peer,at:=range n.recentHello {
		if _,ok:=n.peers[peer];ok && time.Since(at)<60*time.Second {count++}
	}
	n.pmu.RUnlock()
	return n.reportHeight,n.reportTime,count
}

type Node struct {
	reportMu sync.Mutex
	recentHello map[string]time.Time
	reportHeight uint64
	reportTime time.Time
	Chain      *Chain
	cfg        NodeConfig
	server     *http.Server
	client       *http.Client
	publicClient *http.Client
	pmu          sync.RWMutex
	peers      map[string]struct{}
	verified   map[string]struct{}
	announced  map[string]struct{}
	failures   map[string]int
	quarantined map[string]time.Time
	syncCursor int
	gossipCursor int
	blockSem   chan struct{}
	rateMu     sync.Mutex
	rate       map[string]requestRateWindow
	checkpointMu sync.Mutex
	checkpointPrivateKey []byte // node-local identity, never a consensus or signing authority
}

const (
	maxKnownPeers                = 128
	maxPeersPerNetgroup          = 4
	maxSyncPeersPerRound         = 8
	maxSyncBlocksPerRound        = 256
	peerFailureDrop              = 6
	deadPeerQuarantine           = 30 * time.Minute
	dnsRefreshInterval           = 5 * time.Minute
	bootstrapRefreshInterval     = 2 * time.Minute
	maxBootstrapManifestBytes    = 64 * 1024
	maxBootstrapManifestPeers    = 64
	maxBootstrapManifestSources  = 8
	smallP2PResponseLimit        = 64 * 1024
	maxConcurrentBlockValidation = 2
	requestRateWindowDuration    = 10 * time.Second
	maxRequestsPerIPWindow       = 320
	maxBlocksPerIPWindow         = 8
	maxHistoryRequestsPerIPWindow = 12
	maxExplorerRequestsPerIPWindow = 60
	maxRateEntries               = 8192
)

type requestRateWindow struct {
	Start time.Time
	Count int
}

type Hello struct {
	ProtocolVersion uint32   `json:"protocol_version"`
	NetworkID       Hash     `json:"network_id"`
	Height          uint64   `json:"height"`
	Tip             Hash     `json:"tip"`
	ChainWork       string   `json:"chain_work"`
	Advertise       string   `json:"advertise,omitempty"`
	Peers           []string `json:"peers,omitempty"`
}

type Status struct {
	Network          string  `json:"network"`
	NetworkID        Hash    `json:"network_id"`
	Height           uint64  `json:"height"`
	Tip              Hash    `json:"tip"`
	ChainWork        string  `json:"chain_work"`
	Issued           uint64  `json:"issued_atoms"`
	IssuedCoins      float64 `json:"issued_coins"`
	MaxSupply        uint64  `json:"max_supply_atoms"`
	Mempool          int     `json:"mempool"`
	Peers            int     `json:"peers"`
	NetworkHashrate  float64 `json:"network_hashrate"`
	PublicAdvertise  string  `json:"public_advertise,omitempty"`
}

type BalanceResponse struct {
	Address   string `json:"address"`
	Spendable uint64 `json:"spendable"`
	Total     uint64 `json:"total"`
}
type TxResponse struct {
	TXID Hash   `json:"txid"`
	Fee  uint64 `json:"fee"`
}
type BlockResponse struct {
	Hash   Hash   `json:"hash"`
	Height uint64 `json:"height"`
}
type MempoolResponse struct {
	Transactions []Transaction `json:"transactions"`
}

type PeerAnnounce struct {
	ProtocolVersion uint32 `json:"protocol_version"`
	NetworkID       Hash   `json:"network_id"`
	Advertise       string `json:"advertise,omitempty"`
	ListenPort      uint16 `json:"listen_port,omitempty"`
}

type BootstrapManifest struct {
	NetworkID Hash     `json:"network_id"`
	Peers     []string `json:"peers"`
	ExpiresAt int64    `json:"expires_at,omitempty"`
}

func (n *Node) PublicAdvertise() string {
	n.pmu.RLock()
	defer n.pmu.RUnlock()
	return n.cfg.Advertise
}

// SetPublicAdvertise enables a newly verified-looking public endpoint at
// runtime (for example after a local router creates a port mapping). Peers
// still callback-verify it before admitting it to public gossip.
func (n *Node) SetPublicAdvertise(raw string) bool {
	adv := normalizePeer(raw)
	if !isPublicAdvertisedPeer(adv) {
		return false
	}
	n.pmu.Lock()
	defer n.pmu.Unlock()
	// Do not call PublicAdvertise while holding the write lock: that accessor
	// takes the same RWMutex for reading and would deadlock.
	if normalizePeer(n.cfg.Advertise) == adv {
		return true
	}
	n.cfg.Advertise = adv
	// A previous announce may have happened before NAT traversal succeeded.
	// Clear this cache so every connected peer gets a fresh announcement.
	n.announced = map[string]struct{}{}
	return true
}

// ClearPublicAdvertise removes a runtime endpoint that this process previously
// installed (for example a temporary UPnP mapping). If expected is non-empty,
// the endpoint is cleared only when it still matches that value.
func (n *Node) ClearPublicAdvertise(expected string) bool {
	want := normalizePeer(expected)
	n.pmu.Lock()
	defer n.pmu.Unlock()
	current := normalizePeer(n.cfg.Advertise)
	if want != "" && current != want {
		return false
	}
	if current == "" {
		return true
	}
	n.cfg.Advertise = ""
	n.announced = map[string]struct{}{}
	return true
}

func NewNode(chain *Chain, cfg NodeConfig) *Node {
	if cfg.LookupHost == nil {
		cfg.LookupHost = net.DefaultResolver.LookupHost
	}
	if strings.TrimSpace(cfg.Advertise) == "" {
		cfg.Advertise = discoverDirectPublicAdvertise(cfg.Listen)
	}
	n := &Node{
		Chain:        chain,
		cfg:          cfg,
		client:       &http.Client{Timeout: 8 * time.Second},
		publicClient: newPublicPeerHTTPClient(cfg.LookupHost),
		peers:        map[string]struct{}{},
		verified:     map[string]struct{}{},
		announced:    map[string]struct{}{},
		failures:     map[string]int{},
		quarantined:  map[string]time.Time{},
		blockSem:     make(chan struct{}, maxConcurrentBlockValidation),
		rate:         map[string]requestRateWindow{},
	}
	// SeedPeers and configured peers are startup hints, not permanent authorities.
	// They may be removed after repeated failures; learned peers from the P2P network
	// are persisted separately and can fully replace the original bootstrap set.
	for _, p := range chain.network.SeedPeers {
		n.addPeer(p)
	}
	for _, p := range cfg.Peers {
		n.addPeer(p)
	}
	n.loadPeerStore()
	return n
}
func discoverDirectPublicAdvertise(listen string) string {
	host, portRaw, err := net.SplitHostPort(strings.TrimSpace(listen))
	if err != nil {
		return ""
	}
	port, err := strconv.Atoi(portRaw)
	if err != nil || port < 1 || port > 65535 {
		return ""
	}
	host = strings.Trim(host, "[]")
	if ip := net.ParseIP(host); ip != nil && !ip.IsUnspecified() {
		if isNonPublicIP(ip) {
			return ""
		}
		return "http://" + net.JoinHostPort(ip.String(), portRaw)
	}
	if host != "" && host != "0.0.0.0" && host != "::" {
		return ""
	}

	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	rawAddrs := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		rawAddrs = append(rawAddrs, addr.String())
	}
	ip := choosePublicInterfaceIP(rawAddrs)
	if ip == "" {
		return ""
	}
	return "http://" + net.JoinHostPort(ip, portRaw)
}

func choosePublicInterfaceIP(rawAddrs []string) string {
	v4 := make([]string, 0, len(rawAddrs))
	v6 := make([]string, 0, len(rawAddrs))
	for _, raw := range rawAddrs {
		if slash := strings.LastIndex(raw, "/"); slash >= 0 {
			raw = raw[:slash]
		}
		ip := net.ParseIP(strings.Trim(raw, "[]"))
		if isNonPublicIP(ip) {
			continue
		}
		if ip4 := ip.To4(); ip4 != nil {
			v4 = append(v4, ip4.String())
		} else {
			v6 = append(v6, ip.String())
		}
	}
	sort.Strings(v4)
	sort.Strings(v6)
	if len(v4) > 0 {
		return v4[0]
	}
	if len(v6) > 0 {
		return v6[0]
	}
	return ""
}

func normalizePeer(p string) string {
	p = strings.TrimSpace(strings.TrimRight(p, "/"))
	if p == "" {
		return ""
	}
	if !strings.HasPrefix(p, "http://") && !strings.HasPrefix(p, "https://") {
		p = "http://" + p
	}
	u, err := url.Parse(p)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}
func isNonPublicIP(ip net.IP) bool {
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true
	}
	// 100.64.0.0/10 is carrier-grade NAT (RFC 6598), not globally reachable.
	if v4 := ip.To4(); v4 != nil && v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
		return true
	}
	// Documentation-only address ranges are never usable public peers.
	if v4 := ip.To4(); v4 != nil {
		if (v4[0] == 192 && v4[1] == 0 && v4[2] == 2) ||
			(v4[0] == 198 && v4[1] == 51 && v4[2] == 100) ||
			(v4[0] == 203 && v4[1] == 0 && v4[2] == 113) {
			return true
		}
	}
	if v6 := ip.To16(); v6 != nil && ip.To4() == nil && v6[0] == 0x20 && v6[1] == 0x01 && v6[2] == 0x0d && v6[3] == 0xb8 {
		return true
	}
	return false
}

func safePublicDNSHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "" || net.ParseIP(strings.Trim(host, "[]")) != nil || !strings.Contains(host, ".") {
		return false
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") || strings.HasSuffix(host, ".home.arpa") {
		return false
	}
	return true
}

// Public gossip accepts globally-routable literal IP endpoints and HTTPS DNS
// endpoints. DNS peers are dialed through a resolver-filtering transport that
// rejects private, loopback, link-local, CGNAT and documentation-only targets.
func isPublicAdvertisedPeer(raw string) bool {
	raw = strings.TrimSpace(strings.TrimRight(raw, "/"))
	if raw == "" {
		return false
	}
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" ||
		(u.Path != "" && u.Path != "/") || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	host := strings.Trim(u.Hostname(), "[]")
	if ip := net.ParseIP(host); ip != nil {
		return !isNonPublicIP(ip)
	}
	return u.Scheme == "https" && safePublicDNSHost(host)
}

func newPublicPeerHTTPClient(lookup func(context.Context, string) ([]string, error)) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		host = strings.Trim(host, "[]")
		if ip := net.ParseIP(host); ip != nil {
			if isNonPublicIP(ip) {
				return nil, fmt.Errorf("refusing non-public peer address %s", ip)
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}
		if !safePublicDNSHost(host) {
			return nil, fmt.Errorf("refusing unsafe peer hostname %q", host)
		}
		resolved, err := lookup(ctx, host)
		if err != nil {
			return nil, err
		}
		publicCount := 0
		var lastErr error
		for _, rawIP := range resolved {
			ip := net.ParseIP(strings.TrimSpace(rawIP))
			if isNonPublicIP(ip) {
				continue
			}
			publicCount++
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		if publicCount == 0 {
			return nil, fmt.Errorf("peer hostname %q resolved to no public addresses", host)
		}
		return nil, lastErr
	}
	return &http.Client{
		Timeout:   8 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (n *Node) clientForPeer(peer string) *http.Client {
	if isPublicAdvertisedPeer(peer) {
		return n.publicClient
	}
	return n.client
}

func dnsPeerGroup(host string) string {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	parts := strings.Split(host, ".")
	if len(parts) < 2 {
		return host
	}
	// Conservative registrable-domain approximation used only for peer diversity,
	// never for trust or consensus. Common second-level ccTLD forms keep one extra
	// label (example.co.uk); ordinary DNS names group at example.com / ts.net.
	n := 2
	if len(parts) >= 3 && len(parts[len(parts)-1]) == 2 {
		switch parts[len(parts)-2] {
		case "co", "com", "net", "org", "gov", "ac":
			n = 3
		}
	}
	return strings.Join(parts[len(parts)-n:], ".")
}

func peerNetgroup(p string) string {
	p = normalizePeer(p)
	u, err := url.Parse(p)
	if err != nil {
		return ""
	}
	host := strings.Trim(u.Hostname(), "[]")
	ip := net.ParseIP(host)
	if ip == nil {
		if u.Scheme == "https" && safePublicDNSHost(host) {
			return "dns:" + dnsPeerGroup(host)
		}
		return ""
	}
	if v4 := ip.To4(); v4 != nil {
		return fmt.Sprintf("v4:%d.%d", v4[0], v4[1])
	}
	v6 := ip.To16()
	if v6 == nil {
		return ""
	}
	return fmt.Sprintf("v6:%02x%02x:%02x%02x", v6[0], v6[1], v6[2], v6[3])
}

func diversePeerOrder(peers []string) []string {
	if len(peers) < 2 {
		return append([]string(nil), peers...)
	}
	buckets := map[string][]string{}
	for _, p := range peers {
		g := peerNetgroup(p)
		if g == "" {
			g = "peer:" + normalizePeer(p)
		}
		buckets[g] = append(buckets[g], p)
	}
	groups := make([]string, 0, len(buckets))
	for g := range buckets {
		groups = append(groups, g)
		sort.Strings(buckets[g])
	}
	sort.Strings(groups)

	out := make([]string, 0, len(peers))
	for round := 0; len(out) < len(peers); round++ {
		added := false
		for _, g := range groups {
			if round < len(buckets[g]) {
				out = append(out, buckets[g][round])
				added = true
			}
		}
		if !added {
			break
		}
	}
	return out
}

func (n *Node) addPeer(p string) {
	p = normalizePeer(p)
	if p == "" || p == normalizePeer(n.PublicAdvertise()) {
		return
	}
	n.pmu.Lock()
	if len(n.peers) < maxKnownPeers {
		n.peers[p] = struct{}{}
	}
	n.pmu.Unlock()
}

func (n *Node) addDiscoveredPeer(p string) {
	p = normalizePeer(p)
	if !isPublicAdvertisedPeer(p) || p == normalizePeer(n.PublicAdvertise()) {
		return
	}
	group := peerNetgroup(p)
	if group == "" {
		return
	}
	n.pmu.Lock()
	if n.verified == nil {
		n.verified = map[string]struct{}{}
	}
	if until, blocked := n.quarantined[p]; blocked {
		if time.Now().Before(until) {
			n.pmu.Unlock()
			return
		}
		delete(n.quarantined, p)
	}
	_, exists := n.peers[p]
	if !exists {
		if len(n.peers) >= maxKnownPeers {
			n.pmu.Unlock()
			return
		}
		groupCount := 0
		for existing := range n.peers {
			if peerNetgroup(existing) == group {
				groupCount++
			}
		}
		if groupCount >= maxPeersPerNetgroup {
			n.pmu.Unlock()
			return
		}
		n.peers[p] = struct{}{}
	}
	_, wasVerified := n.verified[p]
	n.verified[p] = struct{}{}
	changed := !exists || !wasVerified
	n.pmu.Unlock()
	if changed {
		n.savePeerStore()
	}
}

// AddPeer schedules callback verification for a peer learned from the public
// P2P network. Only endpoints that answer with the exact protocol version and
// Network ID are promoted into the verified/persistent gossip set.
func (n *Node) AddPeer(p string) { go n.verifyAndAddPeer(p) }

// AddLocalPeer adds an explicitly discovered local/private peer for the current
// process. Local peers are deliberately not gossiped to the public network and
// are not written to the public peer store. They are ordinary transient peers:
// if they disappear they are pruned like any other failed connection.
func (n *Node) AddLocalPeer(p string) { n.addPeer(p) }

func (n *Node) peerList() []string {
	n.pmu.RLock()
	defer n.pmu.RUnlock()
	p := make([]string, 0, len(n.peers))
	for x := range n.peers {
		p = append(p, x)
	}
	sort.Strings(p)
	return p
}

func (n *Node) publicPeerList() []string {
	n.pmu.RLock()
	out := make([]string, 0, len(n.peers))
	for p := range n.peers {
		if _, ok := n.verified[p]; ok && isPublicAdvertisedPeer(p) {
			out = append(out, p)
		}
	}
	n.pmu.RUnlock()
	return diversePeerOrder(out)
}

// advertisedPeerList returns a bounded, rotating window of public peers for
// gossip. Rotation is important once the peer table grows beyond one hello
// response: without it, lexicographically later peers would almost never be
// propagated and the network could converge on the same small bootstrap set.
func (n *Node) advertisedPeerList() []string {
	all := n.publicPeerList()
	if len(all) <= 32 {
		return all
	}
	n.pmu.Lock()
	start := n.gossipCursor % len(all)
	n.gossipCursor = (start + 32) % len(all)
	n.pmu.Unlock()

	out := make([]string, 0, 32)
	for i := 0; i < 32; i++ {
		out = append(out, all[(start+i)%len(all)])
	}
	return out
}

// persistentPeerList is deliberately not bounded by the hello/gossip response
// limit. A node should retain every useful public peer it has learned (up to
// maxKnownPeers), so it can reconnect after bootstrap manifests, GitHub or
// several previously known peers disappear.
func (n *Node) persistentPeerList() []string {
	all := n.publicPeerList()
	if len(all) > maxKnownPeers {
		all = all[:maxKnownPeers]
	}
	return all
}

func (n *Node) loadPeerStore() {
	if n.cfg.PeerStorePath == "" {
		return
	}
	b, err := os.ReadFile(n.cfg.PeerStorePath)
	if err != nil {
		return
	}
	var peers []string
	if json.Unmarshal(b, &peers) != nil {
		return
	}
	for _, p := range peers {
		n.addDiscoveredPeer(p)
	}
}

func (n *Node) savePeerStore() {
	if n.cfg.PeerStorePath == "" {
		return
	}
	peers := n.persistentPeerList()
	b, err := json.MarshalIndent(peers, "", "  ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(n.cfg.PeerStorePath), 0700)
	tmp := n.cfg.PeerStorePath + ".tmp"
	if os.WriteFile(tmp, b, 0600) == nil {
		_ = os.Rename(tmp, n.cfg.PeerStorePath)
	}
}

func validBootstrapManifestURL(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return "", false
	}
	// A bootstrap manifest is public metadata. Credentials, fragments and
	// non-HTTPS transports are deliberately rejected. Query strings are allowed
	// because immutable/raw hosting endpoints may use them.
	return u.String(), true
}

func isSafeManifestPeer(raw string) bool {
	return isPublicAdvertisedPeer(raw)
}

func (n *Node) addManifestPeer(raw string) bool {
	if !isSafeManifestPeer(raw) {
		return false
	}
	p := normalizePeer(raw)
	if p == "" || p == normalizePeer(n.PublicAdvertise()) {
		return false
	}
	group := peerNetgroup(p)
	if group == "" {
		return false
	}
	n.pmu.Lock()
	defer n.pmu.Unlock()
	if until, blocked := n.quarantined[p]; blocked {
		if time.Now().Before(until) {
			return false
		}
		delete(n.quarantined, p)
	}
	if _, exists := n.peers[p]; exists || len(n.peers) >= maxKnownPeers {
		return false
	}
	groupCount := 0
	for existing := range n.peers {
		if peerNetgroup(existing) == group {
			groupCount++
		}
	}
	if groupCount >= maxPeersPerNetgroup {
		return false
	}
	n.peers[p] = struct{}{}
	// Manifest peers are intentionally not put in n.bootstrap: if a tunnel or
	// remote endpoint disappears, normal failure pruning must be able to remove it.
	return true
}

func (n *Node) refreshBootstrapManifests(ctx context.Context) {
	sources := n.Chain.network.BootstrapManifests
	if len(sources) > maxBootstrapManifestSources {
		sources = sources[:maxBootstrapManifestSources]
	}
	for _, raw := range sources {
		manifestURL, ok := validBootstrapManifestURL(raw)
		if !ok {
			log.Printf("bootstrap manifest rejected: %q", raw)
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
		if err != nil {
			continue
		}
		req.Header.Set("Accept", "application/json")
		resp, err := n.client.Do(req)
		if err != nil {
			log.Printf("bootstrap manifest %s failed: %v", manifestURL, err)
			continue
		}
		func() {
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				log.Printf("bootstrap manifest %s: %s", manifestURL, resp.Status)
				return
			}
			lr := io.LimitReader(resp.Body, maxBootstrapManifestBytes+1)
			b, err := io.ReadAll(lr)
			if err != nil || len(b) > maxBootstrapManifestBytes {
				log.Printf("bootstrap manifest %s is unreadable or too large", manifestURL)
				return
			}
			var m BootstrapManifest
			dec := json.NewDecoder(bytes.NewReader(b))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&m); err != nil {
				log.Printf("bootstrap manifest %s decode failed: %v", manifestURL, err)
				return
			}
			var trailing any
			if err := dec.Decode(&trailing); err != io.EOF {
				log.Printf("bootstrap manifest %s has trailing JSON data", manifestURL)
				return
			}
			if m.NetworkID != n.Chain.NetworkID() {
				log.Printf("bootstrap manifest %s is for a different network", manifestURL)
				return
			}
			if m.ExpiresAt != 0 && time.Now().Unix() > m.ExpiresAt {
				log.Printf("bootstrap manifest %s is expired", manifestURL)
				return
			}
			peers := m.Peers
			if len(peers) > maxBootstrapManifestPeers {
				peers = peers[:maxBootstrapManifestPeers]
			}
			accepted := 0
			for _, peer := range peers {
				if n.addManifestPeer(peer) {
					accepted++
					go n.verifyAndAddPeer(peer)
				}
			}
			// Manifest entries remain transient candidates until their own
			// /p2p/hello callback proves protocol version + exact Network ID.
			// Only then can addDiscoveredPeer persist and gossip them.
			log.Printf("bootstrap manifest %s accepted for verification: %d/%d peer(s)", manifestURL, accepted, len(peers))
		}()
	}
}

func parseSeedHost(s string) (string, int) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", DefaultP2PPort
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || u.Hostname() == "" {
			return "", DefaultP2PPort
		}
		port := DefaultP2PPort
		if u.Port() != "" {
			if _, err := fmt.Sscanf(u.Port(), "%d", &port); err != nil || port < 1 || port > 65535 {
				return "", DefaultP2PPort
			}
		}
		return u.Hostname(), port
	}
	if host, portText, err := net.SplitHostPort(s); err == nil {
		port := DefaultP2PPort
		if _, err := fmt.Sscanf(portText, "%d", &port); err != nil || port < 1 || port > 65535 {
			return "", DefaultP2PPort
		}
		return strings.Trim(host, "[]"), port
	}
	return strings.Trim(s, "[]"), DefaultP2PPort
}

func (n *Node) refreshDNSSeeds(ctx context.Context) {
	for _, seed := range n.Chain.network.DNSSeeds {
		host, port := parseSeedHost(seed)
		if host == "" {
			continue
		}
		ips, err := n.cfg.LookupHost(ctx, host)
		if err != nil {
			log.Printf("dns seed %s failed: %v", host, err)
			continue
		}
		for _, raw := range ips {
			ip := net.ParseIP(strings.TrimSpace(raw))
			if isNonPublicIP(ip) {
				continue
			}
			peer := "http://" + net.JoinHostPort(ip.String(), fmt.Sprintf("%d", port))
			// DNS results are discovery candidates only. They can participate in
			// sync attempts, but publicPeerList excludes them until recordPeerSuccess
			// verifies protocol + Network ID through a real /p2p/hello exchange.
			n.addPeer(peer)
		}
	}
}

func listenPort(listen string) uint16 {
	_, p, err := net.SplitHostPort(listen)
	if err != nil {
		return 0
	}
	var port int
	if _, err = fmt.Sscanf(p, "%d", &port); err != nil || port < 1 || port > 65535 {
		return 0
	}
	return uint16(port)
}

func observedAnnouncementPeer(remoteAddr string, port uint16) string {
	if port == 0 {
		return ""
	}
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return ""
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if isNonPublicIP(ip) {
		return ""
	}
	return "http://" + net.JoinHostPort(ip.String(), fmt.Sprintf("%d", port))
}

func (n *Node) recordPeerSuccess(peer string) {
	peer = normalizePeer(peer)
	if peer == "" {
		return
	}
	n.pmu.Lock()
	if n.verified == nil {
		n.verified = map[string]struct{}{}
	}
	delete(n.failures, peer)
	_, wasVerified := n.verified[peer]
	if isPublicAdvertisedPeer(peer) {
		n.verified[peer] = struct{}{}
	}
	n.pmu.Unlock()
	if !wasVerified && isPublicAdvertisedPeer(peer) {
		n.savePeerStore()
	}
}

func (n *Node) quarantinePeer(peer string) {
	peer = normalizePeer(peer)
	if peer == "" {
		return
	}
	n.pmu.Lock()
	delete(n.peers, peer)
	delete(n.verified, peer)
	delete(n.failures, peer)
	delete(n.announced, peer)
	n.quarantined[peer] = time.Now().Add(deadPeerQuarantine)
	n.pmu.Unlock()
	go n.savePeerStore()
}

func (n *Node) recordPeerFailure(peer string) {
	n.pmu.Lock()
	n.failures[peer]++
	drop := n.failures[peer] >= peerFailureDrop
	n.pmu.Unlock()
	if drop {
		n.quarantinePeer(peer)
	}
}

func isPermanentPeerLookupFailure(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}

func (n *Node) recordPeerError(peer string, err error) {
	if isPermanentPeerLookupFailure(err) {
		n.quarantinePeer(peer)
		return
	}
	n.recordPeerFailure(peer)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func readJSON(w http.ResponseWriter, r *http.Request, max int64, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, max)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeJSON(w, 400, map[string]string{"error": "request must contain exactly one JSON value"})
		return false
	}
	return true
}

func (n *Node) acquireBlockValidation() bool {
	select {
	case n.blockSem <- struct{}{}:
		return true
	default:
		return false
	}
}

func (n *Node) releaseBlockValidation() {
	<-n.blockSem
}

func requestSourceIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return ""
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil {
		return ""
	}
	return ip.String()
}

func (n *Node) allowRate(key string, max int) bool {
	if key == "" || max <= 0 {
		return true
	}
	now := time.Now()
	n.rateMu.Lock()
	defer n.rateMu.Unlock()
	if len(n.rate) >= maxRateEntries {
		for k, v := range n.rate {
			if now.Sub(v.Start) >= 2*requestRateWindowDuration {
				delete(n.rate, k)
			}
		}
		if len(n.rate) >= maxRateEntries {
			if _, ok := n.rate[key]; !ok {
				return false
			}
		}
	}
	w := n.rate[key]
	if w.Start.IsZero() || now.Sub(w.Start) >= requestRateWindowDuration {
		w = requestRateWindow{Start: now}
	}
	if w.Count >= max {
		n.rate[key] = w
		return false
	}
	w.Count++
	n.rate[key] = w
	return true
}

func (n *Node) allowRequest(r *http.Request) bool {
	ip := requestSourceIP(r.RemoteAddr)
	return n.allowRate(ip+"|all", maxRequestsPerIPWindow)
}

func (n *Node) allowBlockRequest(r *http.Request) bool {
	ip := requestSourceIP(r.RemoteAddr)
	return n.allowRate(ip+"|block", maxBlocksPerIPWindow)
}

func (n *Node) allowHistoryRequest(r *http.Request) bool {
	ip := requestSourceIP(r.RemoteAddr)
	return n.allowRate(ip+"|history", maxHistoryRequestsPerIPWindow)
}

func (n *Node) allowExplorerRequest(r *http.Request) bool {
	ip := requestSourceIP(r.RemoteAddr)
	return n.allowRate(ip+"|explorer", maxExplorerRequestsPerIPWindow)
}

func (n *Node) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/explorer", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, explorerIndexHTML)
	})
	mux.HandleFunc("/explorer/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, explorerIndexHTML)
	})
	mux.HandleFunc("/v1/explorer/blocks", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if !n.allowExplorerRequest(r) {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "explorer request rate limit exceeded"})
			return
		}
		limit := 20
		if raw := r.URL.Query().Get("limit"); raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil || v < 1 || v > 100 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid block limit"})
				return
			}
			limit = v
		}
		writeJSON(w, http.StatusOK, map[string]any{"blocks": n.Chain.ExplorerRecentBlocks(limit)})
	})
	mux.HandleFunc("/v1/explorer/block", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if !n.allowExplorerRequest(r) {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "explorer request rate limit exceeded"})
			return
		}
		var height *uint64
		if raw := r.URL.Query().Get("height"); raw != "" {
			h, err := strconv.ParseUint(raw, 10, 64)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid block height"})
				return
			}
			height = &h
		}
		view, ok, err := n.Chain.ExplorerBlock(height, r.URL.Query().Get("hash"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "block not found"})
			return
		}
		writeJSON(w, http.StatusOK, view)
	})
	mux.HandleFunc("/v1/explorer/tx", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if !n.allowExplorerRequest(r) {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "explorer request rate limit exceeded"})
			return
		}
		view, ok, err := n.Chain.ExplorerTransaction(r.URL.Query().Get("txid"))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "transaction not found"})
			return
		}
		writeJSON(w, http.StatusOK, view)
	})
	mux.HandleFunc("/v1/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			w.WriteHeader(405)
			return
		}
		st := n.Chain.State()
		writeJSON(w, 200, Status{Network: n.Chain.network.Name, NetworkID: n.Chain.NetworkID(), Height: st.Height, Tip: st.Tip, ChainWork: st.ChainWork, Issued: st.Issued, IssuedCoins: float64(st.Issued) / float64(Coin), MaxSupply: MaxSupplyAtoms, Mempool: n.Chain.MempoolSize(), Peers: len(n.peerList()), NetworkHashrate: n.Chain.EstimatedNetworkHashrate(DifficultyWindow), PublicAdvertise: n.PublicAdvertise()})
	})
	mux.HandleFunc("/v1/balance", func(w http.ResponseWriter, r *http.Request) {
		addr := r.URL.Query().Get("address")
		sp, total, err := n.Chain.Balance(addr)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, BalanceResponse{addr, sp, total})
	})
	mux.HandleFunc("/v1/history", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			w.WriteHeader(405)
			return
		}
		if !n.allowHistoryRequest(r) {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "history request rate limit exceeded"})
			return
		}
		addr := r.URL.Query().Get("address")
		limit := 100
		if raw := r.URL.Query().Get("limit"); raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil || v < 1 {
				writeJSON(w, 400, map[string]string{"error": "invalid history limit"})
				return
			}
			if v > 250 {
				v = 250
			}
			limit = v
		}
		items, err := n.Chain.HistoryForAddress(addr, limit)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"address": addr, "height": n.Chain.Height(), "items": items})
	})
	mux.HandleFunc("/v1/utxos", func(w http.ResponseWriter, r *http.Request) {
		addr := r.URL.Query().Get("address")
		u, err := n.Chain.UTXOsForAddress(addr, false)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, u)
	})
	mux.HandleFunc("/v1/template", func(w http.ResponseWriter, r *http.Request) {
		addr := r.URL.Query().Get("address")
		b, err := n.Chain.BuildTemplate(addr)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, b)
	})
	mux.HandleFunc("/v1/tx", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			w.WriteHeader(405)
			return
		}
		var tx Transaction
		if !readJSON(w, r, MaxTxBytes*2, &tx) {
			return
		}
		fee, err := n.Chain.AddMempool(tx)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		id := tx.ID()
		writeJSON(w, 200, TxResponse{id, fee})
		go n.broadcast("/p2p/tx", tx, "")
	})
	mux.HandleFunc("/v1/block", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			w.WriteHeader(405)
			return
		}
		if !n.allowBlockRequest(r) {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "block submission rate limit exceeded"})
			return
		}
		var b Block
		if !readJSON(w, r, MaxBlockBytes+64*1024, &b) {
			return
		}
		if !n.acquireBlockValidation() {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "proof-of-work validator busy"})
			return
		}
		err := n.Chain.AddBlock(&b)
		n.releaseBlockValidation()
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, BlockResponse{b.Hash(), b.Header.Height})
		go n.broadcast("/p2p/block", b, "")
	})

	// Advisory P2P checkpoints: each full node signs its OWN independently
	// validated canonical chain state every 256 heights. Signatures only
	// authenticate node identity, not historical consensus or peer majority.
	// Never use these attestations as automatic consensus trust anchors.
	mux.HandleFunc("/p2p/checkpoint",func(w http.ResponseWriter,r *http.Request){
		if r.Method!=http.MethodGet {w.WriteHeader(http.StatusMethodNotAllowed);return}
		if !n.allowBlockRequest(r) {
			writeJSON(w,http.StatusTooManyRequests,map[string]string{"error":"checkpoint request rate limit exceeded"})
			return
		}
		att,err:=n.SignedCheckpoint()
		if err!=nil {
			writeJSON(w,http.StatusServiceUnavailable,map[string]string{"error":err.Error()})
			return
		}
		writeJSON(w,http.StatusOK,att)
	})

	mux.HandleFunc("/p2p/headers", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if !n.allowBlockRequest(r) {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "header request rate limit exceeded"})
			return
		}
		start, err := strconv.ParseUint(r.URL.Query().Get("start"), 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid start height"})
			return
		}
		limit := 64
		if raw := r.URL.Query().Get("limit"); raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil || v < 1 || v > 256 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid header limit"})
				return
			}
			limit = v
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"start":   start,
			"headers": n.Chain.Headers(start, limit),
		})
	})

	mux.HandleFunc("/p2p/hello", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			w.WriteHeader(405)
			return
		}
		st := n.Chain.State()
		writeJSON(w, 200, Hello{1, n.Chain.NetworkID(), st.Height, st.Tip, st.ChainWork, n.PublicAdvertise(), n.advertisedPeerList()})
	})
	mux.HandleFunc("/p2p/announce", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			w.WriteHeader(405)
			return
		}
		var a PeerAnnounce
		if !readJSON(w, r, 16<<10, &a) {
			return
		}
		if a.ProtocolVersion != 1 || a.NetworkID != n.Chain.NetworkID() {
			writeJSON(w, 400, map[string]string{"error": "invalid peer announcement"})
			return
		}
		peer := ""
		if isPublicAdvertisedPeer(a.Advertise) {
			peer = normalizePeer(a.Advertise)
		} else {
			peer = observedAnnouncementPeer(r.RemoteAddr, a.ListenPort)
		}
		if peer == "" {
			writeJSON(w, 400, map[string]string{"error": "peer is not publicly reachable"})
			return
		}
		go n.verifyAndAddPeer(peer)
		writeJSON(w, 202, map[string]bool{"accepted": true})
	})
	mux.HandleFunc("/p2p/blockhash", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			w.WriteHeader(405)
			return
		}
		h, err := parseHeight(r.URL.Query().Get("height"))
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		b, ok := n.Chain.Block(h)
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "height not found"})
			return
		}
		writeJSON(w, 200, map[string]any{"height": h, "hash": b.Hash()})
	})
	mux.HandleFunc("/p2p/getblock", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			w.WriteHeader(405)
			return
		}
		h, err := parseHeight(r.URL.Query().Get("height"))
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		b, ok := n.Chain.Block(h)
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "height not found"})
			return
		}
		writeJSON(w, 200, b)
	})
	mux.HandleFunc("/p2p/mempool", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			w.WriteHeader(405)
			return
		}
		// Keep a catch-up response comfortably below the normal block-response cap.
		writeJSON(w, 200, MempoolResponse{Transactions: n.Chain.MempoolTransactions(MaxBlockBytes / 2)})
	})
	mux.HandleFunc("/p2p/tx", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			w.WriteHeader(405)
			return
		}
		var tx Transaction
		if !readJSON(w, r, MaxTxBytes*2, &tx) {
			return
		}
		fee, err := n.Chain.AddMempool(tx)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, TxResponse{tx.ID(), fee})
		go n.broadcast("/p2p/tx", tx, "")
	})
	mux.HandleFunc("/p2p/block", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			w.WriteHeader(405)
			return
		}
		if !n.allowBlockRequest(r) {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "block submission rate limit exceeded"})
			return
		}
		var b Block
		if !readJSON(w, r, MaxBlockBytes+64*1024, &b) {
			return
		}
		if !n.acquireBlockValidation() {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "proof-of-work validator busy"})
			return
		}
		err := n.Chain.AddBlock(&b)
		n.releaseBlockValidation()
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, BlockResponse{b.Hash(), b.Header.Height})
		go n.broadcast("/p2p/block", b, "")
	})
	rateLimited := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !n.allowRequest(r) {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "request rate limit exceeded"})
			return
		}
		mux.ServeHTTP(w, r)
	})
	return securityHeaders(limitConcurrent(rateLimited, 96))
}
func limitConcurrent(next http.Handler, max int) http.Handler {
	sem := make(chan struct{}, max)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
			next.ServeHTTP(w, r)
		default:
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "node busy"})
		}
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}
func parseHeight(s string) (uint64, error) {
	if s == "" {
		return 0, errors.New("height required")
	}
	h, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, errors.New("invalid height")
	}
	return h, nil
}

func (n *Node) Run(ctx context.Context) error {
	n.server = &http.Server{Addr: n.cfg.Listen, Handler: n.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 20 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 * 1024}
	go n.syncLoop(ctx)
	go n.checkpointLoop(ctx) // advisory checkpoints never gate block validation
	errc := make(chan error, 1)
	go func() {
		log.Printf("AuronQ node listening on %s network=%s id=%s", n.cfg.Listen, n.Chain.network.Name, n.Chain.NetworkID().String()[:16])
		errc <- n.server.ListenAndServe()
	}()
	select {
	case <-ctx.Done():
		sdctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		return n.server.Shutdown(sdctx)
	case err := <-errc:
		if err == http.ErrServerClosed {
			return nil
		}
		return err
	}
}

func (n *Node) broadcast(path string, v any, skip string) {
	b, _ := json.Marshal(v)
	for _, p := range n.peerList() {
		if p == skip {
			continue
		}
		go func(peer string) {
			req, _ := http.NewRequest("POST", peer+path, bytes.NewReader(b))
			req.Header.Set("Content-Type", "application/json")
			resp, err := n.clientForPeer(peer).Do(req)
			if err == nil {
				io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
			}
		}(p)
	}
}

func (n *Node) syncLoop(ctx context.Context) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	dns := time.NewTicker(dnsRefreshInterval)
	defer dns.Stop()
	bootstrap := time.NewTicker(bootstrapRefreshInterval)
	defer bootstrap.Stop()
	n.refreshDNSSeeds(ctx)
	n.refreshBootstrapManifests(ctx)
	n.syncAll()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n.syncAll()
		case <-dns.C:
			n.refreshDNSSeeds(ctx)
		case <-bootstrap.C:
			n.refreshBootstrapManifests(ctx)
		}
	}
}
func (n *Node) syncAll() {
	// Interleave netgroups before applying the rotating cursor. A collection of
	// peers from one subnet/provider/domain therefore cannot crowd every slot in
	// a sync round merely by sorting next to each other.
	peers := diversePeerOrder(n.peerList())
	if len(peers) == 0 {
		return
	}
	n.pmu.Lock()
	start := n.syncCursor % len(peers)
	count := len(peers)
	if count > maxSyncPeersPerRound {
		count = maxSyncPeersPerRound
	}
	n.syncCursor = (start + count) % len(peers)
	n.pmu.Unlock()
	for i := 0; i < count; i++ {
		p := peers[(start+i)%len(peers)]
		if err := n.syncPeer(p); err != nil {
			log.Printf("sync from %s failed: %v", p, err)
			n.recordPeerError(p, err)
			continue
		}
		n.recordPeerSuccess(p)
	}
}
func (n *Node) getJSONLimit(peer, path string, maxBytes int64, out any) error {
	client := n.clientForPeer(peer)
	resp, err := client.Get(peer + path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("peer %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, maxBytes))
	if err := dec.Decode(out); err != nil {
		return err
	}
	return nil
}

func (n *Node) getJSON(peer, path string, out any) error {
	return n.getJSONLimit(peer, path, int64(MaxBlockBytes+64*1024), out)
}

// postPeerJSON sends a bounded P2P POST and requires a successful HTTP status.
// It is used by catch-up push so an outbound-only node can repair a public
// bootstrap peer that missed a previously broadcast block.
func (n *Node) postPeerJSON(peer, path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", peer+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.clientForPeer(peer).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("peer %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

// pushMissingExtension retries propagation when the remote peer is behind on
// the exact same branch. This matters for NAT/outbound-only nodes: if the
// original block broadcast failed transiently, the public seed cannot dial
// back to the miner, so the miner must repair the seed on a later sync round.
func (n *Node) pushMissingExtension(peer string, hello Hello, local ChainState) (bool, error) {
	if hello.Height >= local.Height {
		return false, nil
	}
	anchor, ok := n.Chain.Block(hello.Height)
	if !ok || anchor.Hash() != hello.Tip {
		return false, nil
	}
	end := local.Height
	if end-hello.Height > maxSyncBlocksPerRound {
		end = hello.Height + maxSyncBlocksPerRound
	}
	for h := hello.Height + 1; h <= end; h++ {
		b, ok := n.Chain.Block(h)
		if !ok {
			return true, fmt.Errorf("local block %d missing", h)
		}
		if err := n.postPeerJSON(peer, "/p2p/block", b); err != nil {
			return true, fmt.Errorf("push block %d: %w", h, err)
		}
	}
	if end > hello.Height {
		log.Printf("pushed extension to %s from height %d to %d", peer, hello.Height, end)
	}
	return true, nil
}
func (n *Node) announceSelf(peer string) {
	adv := normalizePeer(n.PublicAdvertise())
	if !isPublicAdvertisedPeer(adv) {
		adv = ""
	}
	port := listenPort(n.cfg.Listen)
	if adv == "" && port == 0 {
		return
	}
	n.pmu.RLock()
	_, done := n.announced[peer]
	n.pmu.RUnlock()
	if done {
		return
	}
	a := PeerAnnounce{ProtocolVersion: 1, NetworkID: n.Chain.NetworkID(), Advertise: adv, ListenPort: port}
	b, _ := json.Marshal(a)
	req, _ := http.NewRequest("POST", peer+"/p2p/announce", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.clientForPeer(peer).Do(req)
	if err != nil {
		return
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		n.pmu.Lock()
		n.announced[peer] = struct{}{}
		n.pmu.Unlock()
	}
}

func (n *Node) verifyAndAddPeer(peer string) bool {
	if !isPublicAdvertisedPeer(peer) {
		return false
	}
	var hello Hello
	if err := n.getJSONLimit(peer, "/p2p/hello", smallP2PResponseLimit, &hello); err != nil {
		return false
	}
	if hello.ProtocolVersion != 1 || hello.NetworkID != n.Chain.NetworkID() {
		return false
	}
	n.addDiscoveredPeer(peer)
	return true
}

func (n *Node) syncPeer(peer string) error {
	var hello Hello
	if err := n.getJSONLimit(peer, "/p2p/hello", smallP2PResponseLimit, &hello); err != nil {
		return fmt.Errorf("hello: %w", err)
	}
	if hello.ProtocolVersion != 1 || hello.NetworkID != n.Chain.NetworkID() {
		return errors.New("peer network mismatch")
	}
	n.reportMu.Lock()
	n.reportHeight, n.reportTime = hello.Height, time.Now()
	if n.recentHello==nil {n.recentHello=make(map[string]time.Time)}
	for p,at:=range n.recentHello {if time.Since(at)>=60*time.Second{delete(n.recentHello,p)}}
	if len(n.recentHello)<maxKnownPeers {n.recentHello[peer]=n.reportTime}
	n.reportMu.Unlock()
	go n.announceSelf(peer)
	if hello.Advertise != "" {
		go n.verifyAndAddPeer(hello.Advertise)
	}
	for _, p := range hello.Peers {
		go n.verifyAndAddPeer(p)
	}
	local := n.Chain.State()
	rw := new(big.Int)
	if _, ok := rw.SetString(hello.ChainWork, 16); !ok {
		return errors.New("bad remote work")
	}
	lw := ChainWorkBig(local)
	if rw.Cmp(lw) <= 0 {
		// If the remote peer is simply behind on our exact branch, proactively
		// repair it. This makes block propagation self-healing after a transient
		// broadcast failure and is essential for outbound-only/NATed miners.
		if pushed, err := n.pushMissingExtension(peer, hello, local); err != nil {
			return err
		} else if pushed {
			return n.syncMempool(peer)
		}
		return n.syncMempool(peer)
	}
	max := local.Height
	if hello.Height < max {
		max = hello.Height
	}
	// Binary-search the common ancestor: hashes match at/below ancestor and differ above it.
	lo, hi := uint64(0), max
	for lo < hi {
		mid := (lo + hi + 1) / 2
		lb, ok := n.Chain.Block(mid)
		if !ok {
			return errors.New("local block missing")
		}
		var rh struct {
			Height uint64 `json:"height"`
			Hash   Hash   `json:"hash"`
		}
		if err := n.getJSONLimit(peer, fmt.Sprintf("/p2p/blockhash?height=%d", mid), smallP2PResponseLimit, &rh); err != nil {
			return fmt.Errorf("blockhash %d: %w", mid, err)
		}
		if lb.Hash() == rh.Hash {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	ancestor := lo
	targetHeight := hello.Height
	if targetHeight-ancestor > maxSyncBlocksPerRound {
		targetHeight = ancestor + maxSyncBlocksPerRound
	}

	// Fast path for the overwhelmingly common case: the peer extends our current
	// tip. Validate and persist each block incrementally instead of copying,
	// replaying and rewriting the entire canonical chain for every sync batch.
	if ancestor == local.Height {
		for h := ancestor + 1; h <= targetHeight; h++ {
			var b Block
			if err := n.getJSON(peer, fmt.Sprintf("/p2p/getblock?height=%d", h), &b); err != nil {
				return fmt.Errorf("getblock %d: %w", h, err)
			}
			if err := n.Chain.AddBlock(&b); err != nil {
				return fmt.Errorf("validate extension block %d: %w", h, err)
			}
		}
		if targetHeight > ancestor {
			log.Printf("synced extension from %s to height %d", peer, targetHeight)
		}
		return n.syncMempool(peer)
	}

	// Competing fork. Compare only suffix work because the shared prefix cancels.
	// Before a full UTXO replay is allowed, each downloaded block must pass header,
	// target, timestamp, merkle and AQM64 proof-of-work validation. This prevents an
	// untrusted peer from forcing an O(chain) replay using fabricated target values.
	//
	// Once the competing branch has enough validated work to justify a reorg, switch
	// to that safe prefix and then continue downloading the rest of the current sync
	// batch through AddBlock. This avoids waiting for another 10-second sync round
	// just to reach a peer tip that was already selected as the better chain.
	batchEnd := targetHeight
	localSuffixWork := n.Chain.WorkAfter(ancestor)
	branchWork := new(big.Int)
	history := n.Chain.RecentBlocksThrough(ancestor, DifficultyWindow+1)
	branch := make([]Block, 0, batchEnd-ancestor)
	reorgHeight := uint64(0)
	for h := ancestor + 1; h <= batchEnd; h++ {
		var b Block
		if err := n.getJSON(peer, fmt.Sprintf("/p2p/getblock?height=%d", h), &b); err != nil {
			return fmt.Errorf("getblock %d: %w", h, err)
		}
		if err := ValidateCandidateEnvelope(&b, history, time.Now().Unix()); err != nil {
			return fmt.Errorf("candidate envelope %d: %w", h, err)
		}
		branch = append(branch, b)
		branchWork.Add(branchWork, WorkForTarget(b.Header.Target))
		history = append(history, b)
		if len(history) > DifficultyWindow+1 {
			history = append([]Block(nil), history[len(history)-(DifficultyWindow+1):]...)
		}
		if branchWork.Cmp(localSuffixWork) > 0 {
			reorgHeight = h
			break
		}
	}
	if reorgHeight == 0 {
		return errors.New("remote fork needs more validated work before reorganization")
	}
	candidate := n.Chain.BlocksThrough(ancestor)
	candidate = append(candidate, branch...)
	if err := n.Chain.ReplaceCanonical(candidate); err != nil {
		return fmt.Errorf("validate downloaded fork through height %d: %w", reorgHeight, err)
	}
	log.Printf("reorganized from %s to height %d", peer, reorgHeight)

	for h := reorgHeight + 1; h <= batchEnd; h++ {
		var b Block
		if err := n.getJSON(peer, fmt.Sprintf("/p2p/getblock?height=%d", h), &b); err != nil {
			return fmt.Errorf("getblock %d after reorg: %w", h, err)
		}
		if err := n.Chain.AddBlock(&b); err != nil {
			return fmt.Errorf("validate extension block %d after reorg: %w", h, err)
		}
	}
	if batchEnd > reorgHeight {
		log.Printf("synced post-reorg extension from %s to height %d", peer, batchEnd)
	}
	return n.syncMempool(peer)
}

func (n *Node) syncMempool(peer string) error {
	var mp MempoolResponse
	if err := n.getJSONLimit(peer, "/p2p/mempool", int64(MaxBlockBytes), &mp); err != nil {
		return fmt.Errorf("mempool: %w", err)
	}
	accepted := 0
	for _, tx := range mp.Transactions {
		if _, err := n.Chain.AddMempool(tx); err != nil {
			// Duplicates, conflicts, already-mined transactions and invalid entries are
			// ignored individually; AddMempool performs the full validation.
			continue
		}
		accepted++
		go n.broadcast("/p2p/tx", tx, peer)
	}
	if accepted > 0 {
		log.Printf("synced %d mempool transaction(s) from %s", accepted, peer)
	}
	return nil
}