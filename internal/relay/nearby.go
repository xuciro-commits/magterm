package relay

// A narrow mDNS DNS-SD lookup for already paired endpoints. The advertisement
// is only an address hint; the existing pinned certificate and mTLS remain
// the authority. We use legacy unicast queries (RFC 6762), so the client
// does not need to take ownership of the system's multicast DNS port.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const nearbyService = "_magterm._tcp.local."
const nearbyTXT = 16
const nearbyPTR = 12
const nearbyMaxPacket = 1400

var nearbyGroup = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}

type NearbyOptions struct {
	Enabled     func() bool
	Independent bool
}

func nearbyInstance(node string) string { return node + "." + nearbyService }

func dnsName(dst []byte, name string) []byte {
	for _, part := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		if len(part) == 0 || len(part) > 63 {
			return nil
		}
		dst = append(dst, byte(len(part)))
		dst = append(dst, part...)
	}
	return append(dst, 0)
}
func readNearbyName(b []byte, off int) (string, int, bool) {
	var labels []string
	next := -1
	for hops := 0; hops < 128; hops++ {
		if off < 0 || off >= len(b) {
			return "", 0, false
		}
		n := int(b[off])
		off++
		if n == 0 {
			if next < 0 {
				next = off
			}
			return strings.Join(labels, ".") + ".", next, true
		}
		if n&0xc0 == 0xc0 {
			if off >= len(b) {
				return "", 0, false
			}
			if next < 0 {
				next = off + 1
			}
			off = ((n & 0x3f) << 8) | int(b[off])
			continue
		}
		if n > 63 || off+n > len(b) {
			return "", 0, false
		}
		labels = append(labels, string(b[off:off+n]))
		off += n
		if len(strings.Join(labels, ".")) > 253 {
			return "", 0, false
		}
	}
	return "", 0, false
}
func dns16(b []byte, v uint16) []byte { return binary.BigEndian.AppendUint16(b, v) }
func dns32(b []byte, v uint32) []byte { return binary.BigEndian.AppendUint32(b, v) }
func nearbyQuery(node string, id uint16) []byte {
	return nearbyTypedQuery(nearbyInstance(node), nearbyTXT, id)
}
func nearbyTypedQuery(name string, typ, id uint16) []byte {
	b := make([]byte, 12)
	binary.BigEndian.PutUint16(b, id)
	binary.BigEndian.PutUint16(b[4:], 1)
	b = dnsName(b, name)
	if b == nil {
		return nil
	}
	return dns16(dns16(b, typ), 1)
}
func nearbyQuestion(b []byte) (string, uint16, int, bool) {
	if len(b) < 12 || len(b) > nearbyMaxPacket || binary.BigEndian.Uint16(b[4:]) != 1 {
		return "", 0, 0, false
	}
	name, off, ok := readNearbyName(b, 12)
	if !ok || off+4 > len(b) || binary.BigEndian.Uint16(b[off+2:])&0x7fff != 1 {
		return "", 0, 0, false
	}
	return strings.ToLower(name), binary.BigEndian.Uint16(b[off:]), off + 4, true
}

func nearbyRecord(b []byte, name string, typ uint16, data []byte) []byte {
	b = dnsName(b, name)
	if b == nil {
		return nil
	}
	b = dns16(b, typ)
	b = dns16(b, 1)
	b = dns32(b, 5)
	b = dns16(b, uint16(len(data)))
	return append(b, data...)
}

func nearbyAnswer(query []byte, node string, c *Candidates, ip net.IP, port int) []byte {
	if len(query) < 12 || binary.BigEndian.Uint16(query[2:])&0xf800 != 0 {
		return nil
	}
	name, typ, _, ok := nearbyQuestion(query)
	instance := nearbyInstance(node)
	if !ok || c == nil {
		return nil
	}
	ptr := name == nearbyService && typ == nearbyPTR
	if !ptr && (name != instance || typ != nearbyTXT) {
		return nil
	}
	raw, e := json.Marshal(c)
	if e != nil || len(raw) > nearbyMaxPacket {
		return nil
	}
	// TXT strings are at most 255 bytes. Number chunks explicitly.
	var txt []byte
	for i, j := 0, 0; i < len(raw); i, j = i+230, j+1 {
		end := min(i+230, len(raw))
		item := append([]byte("c"+strconv.Itoa(j)+"="), raw[i:end]...)
		txt = append(txt, byte(len(item)))
		txt = append(txt, item...)
	}
	out := make([]byte, 12)
	copy(out[:2], query[:2])
	binary.BigEndian.PutUint16(out[2:], 0x8400)
	binary.BigEndian.PutUint16(out[4:], 1)
	binary.BigEndian.PutUint16(out[6:], 1)
	out = dnsName(out, name)
	out = dns16(dns16(out, typ), 1)
	if ptr {
		binary.BigEndian.PutUint16(out[10:], 3)
		out = nearbyRecord(out, nearbyService, nearbyPTR, dnsName(nil, instance))
		target := node + ".local."
		srv := dns16(dns16(dns16(nil, 0), 0), uint16(port))
		srv = dnsName(srv, target)
		out = nearbyRecord(out, instance, 33, srv)
		out = nearbyRecord(out, instance, nearbyTXT, txt)
		out = nearbyRecord(out, target, 1, ip.To4())
	} else {
		out = nearbyRecord(out, instance, nearbyTXT, txt)
	}
	if len(out) > nearbyMaxPacket {
		return nil
	}
	return out
}

// NearbyOffer is a signed address advertisement, not a trusted device.
// Its pin must be compared with the one-time code from the target owner.
type NearbyOffer struct {
	Node      string   `json:"node"`
	Pin       string   `json:"pin"`
	Addresses []string `json:"addresses"`
}

func readNearbyAnswer(b []byte, node, pin string, id uint16) []string {
	c := readNearbyCandidates(b, nearbyInstance(node), nearbyTXT, nearbyInstance(node), id)
	return verifiedCandidates(node, pin, c)
}

func readNearbyCandidates(b []byte, question string, qtype uint16, instance string, id uint16) *Candidates {
	if len(b) < 12 || len(b) > nearbyMaxPacket || binary.BigEndian.Uint16(b) != id || binary.BigEndian.Uint16(b[2:])&0x800f != 0x8000 {
		return nil
	}
	name, typ, off, ok := nearbyQuestion(b)
	if !ok || name != question || typ != qtype {
		return nil
	}
	records := int(binary.BigEndian.Uint16(b[6:])) + int(binary.BigEndian.Uint16(b[8:])) + int(binary.BigEndian.Uint16(b[10:]))
	if records > 64 {
		return nil
	}
	for range records {
		name, end, ok := readNearbyName(b, off)
		if !ok || end+10 > len(b) {
			return nil
		}
		typ := binary.BigEndian.Uint16(b[end:])
		class := binary.BigEndian.Uint16(b[end+2:]) & 0x7fff
		size := int(binary.BigEndian.Uint16(b[end+8:]))
		off = end + 10 + size
		if off > len(b) {
			return nil
		}
		if strings.ToLower(name) != instance || typ != nearbyTXT || class != 1 {
			continue
		}
		data := b[end+10 : off]
		var raw []byte
		for j := 0; len(data) > 0; j++ {
			n := int(data[0])
			data = data[1:]
			if n > len(data) {
				return nil
			}
			prefix := "c" + strconv.Itoa(j) + "="
			if !strings.HasPrefix(string(data[:n]), prefix) {
				return nil
			}
			raw = append(raw, data[len(prefix):n]...)
			data = data[n:]
		}
		var c Candidates
		if json.Unmarshal(raw, &c) != nil {
			return nil
		}
		return &c
	}
	return nil
}

// DiscoverNearbyOffers returns only temporary, explicitly opened pairing
// windows. Never authorize from this list alone.
func DiscoverNearbyOffers(ctx context.Context) []NearbyOffer {
	interfaces := nearbyInterfaces()
	results := make(chan []NearbyOffer, len(interfaces))
	for _, i := range interfaces {
		go func() { results <- browseNearbyInterface(ctx, i) }()
	}
	unique := map[string]NearbyOffer{}
	for range interfaces {
		select {
		case <-ctx.Done():
			return offerList(unique)
		case offers := <-results:
			for _, o := range offers {
				unique[o.Pin] = o
			}
		}
	}
	return offerList(unique)
}
func offerList(m map[string]NearbyOffer) []NearbyOffer {
	out := make([]NearbyOffer, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b NearbyOffer) int { return strings.Compare(a.Node, b.Node) })
	return out
}
func browseNearbyInterface(ctx context.Context, i nearbyInterface) []NearbyOffer {
	c, e := net.ListenUDP("udp4", &net.UDPAddr{IP: i.ip})
	if e != nil {
		return nil
	}
	defer c.Close()
	if !setNearbyInterface(c, i) {
		return nil
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	c.SetDeadline(time.Now().Add(600 * time.Millisecond))
	var nonce [2]byte
	if _, e = rand.Read(nonce[:]); e != nil {
		return nil
	}
	id := binary.BigEndian.Uint16(nonce[:])
	if _, e = c.WriteToUDP(nearbyTypedQuery(nearbyService, nearbyPTR, id), nearbyGroup); e != nil {
		return nil
	}
	buf := make([]byte, nearbyMaxPacket+1)
	out := []NearbyOffer{}
	for len(out) < 32 {
		n, src, e := c.ReadFromUDP(buf)
		if e != nil {
			return out
		}
		if n > nearbyMaxPacket || src.Port != 5353 || !i.subnet.Contains(src.IP) {
			continue
		}
		b := buf[:n]
		name, typ, off, ok := nearbyQuestion(b)
		if !ok || name != nearbyService || typ != nearbyPTR || binary.BigEndian.Uint16(b) != id || binary.BigEndian.Uint16(b[2:])&0x800f != 0x8000 {
			continue
		}
		// Our responders put the PTR first, with the signed TXT in additional records.
		name, end, ok := readNearbyName(b, off)
		if !ok || name != nearbyService || end+10 > len(b) || binary.BigEndian.Uint16(b[end:]) != nearbyPTR {
			continue
		}
		instance, _, ok := readNearbyName(b, end+10)
		if !ok || !strings.HasPrefix(instance, "pair-") || !strings.HasSuffix(instance, "."+nearbyService) {
			continue
		}
		node := strings.TrimSuffix(instance, "."+nearbyService)
		if len(node) != len("pair-nd_")+16 {
			continue
		}
		candidates := readNearbyCandidates(b, nearbyService, nearbyPTR, instance, id)
		if candidates == nil {
			continue
		}
		der, e := base64.StdEncoding.DecodeString(candidates.Cert)
		if e != nil {
			continue
		}
		h := sha256.Sum256(der)
		pin := "fp_" + hex.EncodeToString(h[:])
		if addresses := verifiedCandidates(node, pin, candidates); len(addresses) > 0 {
			out = append(out, NearbyOffer{Node: strings.TrimPrefix(node, "pair-"), Pin: pin, Addresses: addresses})
		}
	}
	return out
}

// LookupPairingAddresses verifies a pairing advertisement against the target
// owner's out-of-band pin before a secret can be transmitted.
func LookupPairingAddresses(ctx context.Context, node, pin string) []string {
	return lookupNearby(ctx, "pair-"+node, pin)
}
func RunPairingAdvertisement(ctx context.Context, node string, self Identity, port int) {
	runNearbyResponder(ctx, NearbyOptions{Enabled: func() bool { return ctx.Err() == nil }}, "pair-"+node, self, port)
}

type nearbyInterface struct {
	iface  net.Interface
	ip     net.IP
	subnet *net.IPNet
}

func nearbyInterfaces() []nearbyInterface {
	ifaces, _ := net.Interfaces()
	var out []nearbyInterface
	for _, ifi := range ifaces {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagMulticast == 0 || ifi.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifi.Addrs()
		for _, addr := range addrs {
			ip, subnet, e := net.ParseCIDR(addr.String())
			if e != nil || ip.To4() == nil || !validCandidate(net.JoinHostPort(ip.String(), "1")) {
				continue
			}
			out = append(out, nearbyInterface{ifi, ip.To4(), subnet})
			if len(out) >= 16 {
				return out
			}
		}
	}
	return out
}

// Only answer link-local requests from the corresponding interface. Never
// advertise a credential or open another execution listener.
func runNearbyResponder(ctx context.Context, opt NearbyOptions, node string, self Identity, port int) {
	type responderSocket struct {
		conn *net.UDPConn
		done chan struct{}
	}
	sockets := map[string]responderSocket{}
	defer func() {
		for _, s := range sockets {
			s.conn.Close()
		}
	}()
	reconcile := func() {
		wanted := map[string]nearbyInterface{}
		if opt.Enabled != nil && opt.Enabled() {
			for _, i := range nearbyInterfaces() {
				wanted[i.iface.Name+"/"+i.ip.String()] = i
			}
		}
		for k, s := range sockets {
			_, keep := wanted[k]
			select {
			case <-s.done:
				keep = false
			default:
			}
			if !keep {
				s.conn.Close()
				delete(sockets, k)
			}
		}
		for k, i := range wanted {
			if _, ok := sockets[k]; ok {
				continue
			}
			c, e := net.ListenMulticastUDP("udp4", &i.iface, nearbyGroup)
			if e != nil {
				continue
			}
			done := make(chan struct{})
			sockets[k] = responderSocket{c, done}
			go func(c *net.UDPConn, i nearbyInterface) {
				defer close(done)
				defer c.Close()
				candidates := signCandidateAddresses(node, self, []string{net.JoinHostPort(i.ip.String(), strconv.Itoa(port))})
				buf := make([]byte, nearbyMaxPacket+1)
				for {
					n, src, e := c.ReadFromUDP(buf)
					if e != nil {
						return
					}
					if n > nearbyMaxPacket || src.Port == 5353 || !i.subnet.Contains(src.IP) || ctx.Err() != nil || !opt.Enabled() {
						continue
					}
					// Avoid signing unrelated queries (including ordinary Bonjour traffic).
					name, typ, _, ok := nearbyQuestion(buf[:n])
					if !ok || !(name == nearbyInstance(node) && typ == nearbyTXT || name == nearbyService && typ == nearbyPTR && strings.HasPrefix(node, "pair-")) {
						continue
					}
					if response := nearbyAnswer(buf[:n], node, candidates, i.ip, port); len(response) > 0 {
						_, _ = c.WriteToUDP(response, src)
					}
				}
			}(c, i)
		}
	}
	reconcile()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			reconcile()
		}
	}
}

func setNearbyInterface(c *net.UDPConn, i nearbyInterface) bool {
	raw, e := c.SyscallConn()
	if e != nil {
		return false
	}
	var sockErr error
	e = raw.Control(func(fd uintptr) {
		sockErr = unix.SetsockoptInet4Addr(int(fd), unix.IPPROTO_IP, unix.IP_MULTICAST_IF, [4]byte(i.ip.To4()))
		if sockErr == nil {
			sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MULTICAST_TTL, 255)
		}
	})
	return e == nil && sockErr == nil
}

func lookupNearbyInterface(ctx context.Context, i nearbyInterface, node, pin string) []string {
	c, e := net.ListenUDP("udp4", &net.UDPAddr{IP: i.ip})
	if e != nil {
		return nil
	}
	defer c.Close()
	if !setNearbyInterface(c, i) {
		return nil
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	deadline := time.Now().Add(500 * time.Millisecond)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	c.SetDeadline(deadline)
	var nonce [2]byte
	if _, e = rand.Read(nonce[:]); e != nil {
		return nil
	}
	id := binary.BigEndian.Uint16(nonce[:])
	q := nearbyQuery(node, id)
	if len(q) == 0 {
		return nil
	}
	if _, e = c.WriteToUDP(q, nearbyGroup); e != nil {
		return nil
	}
	buf := make([]byte, nearbyMaxPacket+1)
	for {
		n, src, e := c.ReadFromUDP(buf)
		if e != nil {
			return nil
		}
		if n > nearbyMaxPacket || src.Port != 5353 || !i.subnet.Contains(src.IP) {
			continue
		}
		if hints := readNearbyAnswer(buf[:n], node, pin, id); len(hints) > 0 {
			return hints
		}
	}
}

func lookupNearby(ctx context.Context, node, pin string) []string {
	interfaces := nearbyInterfaces()
	if len(interfaces) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan []string, len(interfaces))
	for _, i := range interfaces {
		go func() { results <- lookupNearbyInterface(ctx, i, node, pin) }()
	}
	for range interfaces {
		select {
		case <-ctx.Done():
			return nil
		case hints := <-results:
			if len(hints) > 0 {
				return hints
			}
		}
	}
	return nil
}
