package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/0xrawsec/golang-etw/etw"
	"golang.org/x/sys/windows"
)

const (
	kernelNetworkProviderGUID = "{7dd42a49-5329-4832-8dfd-43d979153a88}"
	kernelNetworkIPv4Keyword  = 0x10
	kernelNetworkIPv6Keyword  = 0x20
)

// The send and receive events are the only records the traffic collector
// consumes. Their payloads are described by the Microsoft-Windows-Kernel-Network
// manifest:
//
//	TCPv4 send   PID u32, size u32, daddr 4, saddr 4, dport u16, sport u16, ...
//	TCPv4 recv   PID u32, size u32, daddr 4, saddr 4, dport u16, sport u16, ...
//	TCPv6 send   PID u32, size u32, daddr 16, saddr 16, ...
//	TCPv6 recv   PID u32, size u32, daddr 16, saddr 16, ...
//
// UDP send/receive records reuse the receive template for their address family.
var trafficEventIDs = []uint16{10, 11, 26, 27, 42, 43, 58, 59}

type trafficRoot struct {
	dir string
	app int
}

// trafficRoots always covers all three applications. Traffic accounting is
// independent of the protection switches, so an application whose switches are
// off must still be observed.
func trafficRoots(_ [appCount]appPolicy, wechatPlugins string) []trafficRoot {
	var roots []trafficRoot
	add := func(dir string, app int) {
		if dir == "" {
			return
		}
		clean := filepath.Clean(dir)
		lower := strings.ToLower(clean)
		for _, existing := range roots {
			if strings.ToLower(existing.dir) == lower {
				return
			}
		}
		roots = append(roots, trafficRoot{dir: clean, app: app})
	}
	for index := 0; index < appCount; index++ {
		for _, dir := range applicationDirs(index, wechatPlugins) {
			add(dir, index)
		}
	}
	return roots
}

func trafficAppForImage(roots []trafficRoot, image string) (int, bool) {
	image = strings.ToLower(filepath.Clean(image))
	for _, root := range roots {
		prefix := strings.ToLower(root.dir) + string(os.PathSeparator)
		if strings.HasPrefix(image, prefix) {
			return root.app, true
		}
	}
	return 0, false
}

type trafficRecord struct {
	PID    uint32
	Size   uint32
	IPv6   bool
	Upload bool
}

// decodeTrafficRecord returns the process, byte count and address family for a
// Kernel-Network send/receive event. Loopback legs are excluded: traffic
// between an application and the local Hexis proxy is counted on the proxy's
// upstream socket, which is the connection whose family actually matters.
func decodeTrafficRecord(eventID uint16, data []byte) (trafficRecord, bool) {
	var record trafficRecord
	addressLength := 4
	switch eventID {
	case 10, 42: // TCPv4/UDPv4 send
		record.Upload = true
	case 11, 43: // TCPv4/UDPv4 receive
	case 26, 58: // TCPv6/UDPv6 send
		record.Upload = true
		record.IPv6 = true
		addressLength = 16
	case 27, 59: // TCPv6/UDPv6 receive
		record.IPv6 = true
		addressLength = 16
	default:
		return trafficRecord{}, false
	}
	if len(data) < 8 {
		return trafficRecord{}, false
	}
	record.PID = binary.LittleEndian.Uint32(data[0:4])
	record.Size = binary.LittleEndian.Uint32(data[4:8])
	if record.PID == 0 || record.Size == 0 {
		return trafficRecord{}, false
	}
	// In send events the destination is the remote side; in receive events the
	// source is the remote side.
	remoteOffset := 8
	if !record.Upload {
		remoteOffset += addressLength
	}
	if len(data) < remoteOffset+addressLength {
		return trafficRecord{}, false
	}
	remote := data[remoteOffset : remoteOffset+addressLength]
	if addressLength == 4 {
		if remote[0] == 127 {
			return trafficRecord{}, false
		}
		return record, true
	}
	var address [16]byte
	copy(address[:], remote)
	ip := net.IP(address[:])
	if ip.IsLoopback() {
		return trafficRecord{}, false
	}
	return record, true
}

// controlWriter serializes messages written by the worker's main loop and the
// traffic collector onto the same control connection.
type controlWriter struct {
	mu   sync.Mutex
	conn net.Conn
}

func (w *controlWriter) Line(line string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, err := fmt.Fprintln(w.conn, line)
	_ = w.conn.SetWriteDeadline(time.Time{})
	return err
}

type trafficCollector struct {
	roots atomic.Pointer[[]trafficRoot]
	out   *controlWriter

	pids   atomic.Pointer[map[uint32]int]
	counts [appCount]trafficCounterSet
	mu     sync.Mutex

	session  *etw.RealTimeSession
	consumer *etw.Consumer
	done     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

func cleanControlError(err error) string {
	text := strings.ReplaceAll(err.Error(), "\r", " ")
	text = strings.ReplaceAll(text, "\n", " ")
	if len(text) > 280 {
		text = text[:280]
	}
	return text
}

type kernelTrafficSession struct {
	session *etw.RealTimeSession
}

func (s *kernelTrafficSession) Stop() {
	if s != nil && s.session != nil {
		_ = s.session.Stop()
	}
}

// startKernelTrafficSession lets the elevated worker own the ETW session. The
// dashboard consumes the session directly, which keeps traffic accounting
// independent from firewall policy updates.
func startKernelTrafficSession() (*kernelTrafficSession, error) {
	session := etw.NewRealTimeSession("Hexis-Network")
	provider := etw.Provider{
		GUID:            kernelNetworkProviderGUID,
		Name:            "Microsoft-Windows-Kernel-Network",
		EnableLevel:     5,
		MatchAnyKeyword: kernelNetworkIPv4Keyword | kernelNetworkIPv6Keyword,
		Filter:          trafficEventIDs,
	}
	if err := session.EnableProvider(provider); err != nil {
		provider.Filter = nil
		if retryErr := session.EnableProvider(provider); retryErr != nil {
			_ = session.Stop()
			return nil, fmt.Errorf("无法开启内核流量统计：%w", retryErr)
		}
	}
	return &kernelTrafficSession{session: session}, nil
}

// startTrafficCollector enables Kernel-Network ETW collection for the
// applications with an active policy. It requires the elevated token the
// firewall worker already has. Failure is reported to the dashboard without
// affecting firewall operation.
func startTrafficCollector(policies [appCount]appPolicy, wechatPlugins string, out *controlWriter) *trafficCollector {
	collector := &trafficCollector{
		out:  out,
		done: make(chan struct{}),
	}
	roots := trafficRoots(policies, wechatPlugins)
	collector.roots.Store(&roots)
	empty := make(map[uint32]int)
	collector.pids.Store(&empty)
	if err := collector.startETW(); err != nil {
		_ = out.Line("TRAFFIC_UNAVAILABLE " + cleanControlError(err))
		return nil
	}
	_ = out.Line("TRAFFIC_READY")
	collector.wg.Add(1)
	go collector.run()
	return collector
}

func (c *trafficCollector) startETW() error {
	session := etw.NewRealTimeSession("Hexis-Network")
	provider := etw.Provider{
		GUID:            kernelNetworkProviderGUID,
		Name:            "Microsoft-Windows-Kernel-Network",
		EnableLevel:     5,
		MatchAnyKeyword: kernelNetworkIPv4Keyword | kernelNetworkIPv6Keyword,
		Filter:          trafficEventIDs,
	}
	if err := session.EnableProvider(provider); err != nil {
		// Older kernels may reject the event-ID filter. Retry without it and
		// let the callback ignore events it does not need.
		provider.Filter = nil
		if retryErr := session.EnableProvider(provider); retryErr != nil {
			_ = session.Stop()
			return fmt.Errorf("无法开启内核流量统计：%w", retryErr)
		}
	}
	consumer := etw.NewRealTimeConsumer(context.Background())
	consumer.EventRecordCallback = c.handleRecord
	consumer.FromSessions(session)
	if err := consumer.Start(); err != nil {
		_ = session.Stop()
		return fmt.Errorf("无法读取内核流量事件：%w", err)
	}
	c.session = session
	c.consumer = consumer
	return nil
}

func (c *trafficCollector) handleRecord(record *etw.EventRecord) bool {
	if record.UserData == 0 || record.UserDataLength == 0 {
		return false
	}
	base := uintptr(unsafe.Pointer(record))
	if record.UserData < base {
		return false
	}
	payload := unsafe.Slice((*byte)(unsafe.Add(unsafe.Pointer(record), record.UserData-base)), int(record.UserDataLength))
	decoded, ok := decodeTrafficRecord(record.EventHeader.EventDescriptor.Id,
		payload)
	if !ok {
		return false
	}
	table := c.pids.Load()
	if table == nil {
		return false
	}
	app, tracked := (*table)[decoded.PID]
	if !tracked {
		return false
	}
	counter := &c.counts[app]
	switch {
	case !decoded.IPv6 && decoded.Upload:
		counter.v4Up.Add(uint64(decoded.Size))
	case !decoded.IPv6:
		counter.v4Down.Add(uint64(decoded.Size))
	case decoded.Upload:
		counter.v6Up.Add(uint64(decoded.Size))
	default:
		counter.v6Down.Add(uint64(decoded.Size))
	}
	return false
}

func (c *trafficCollector) refreshPIDs() {
	roots := c.roots.Load()
	if roots == nil {
		table := make(map[uint32]int)
		c.pids.Store(&table)
		return
	}
	table := scanTrafficProcesses(*roots)
	c.pids.Store(&table)
}

func scanTrafficProcesses(roots []trafficRoot) map[uint32]int {
	table := make(map[uint32]int)
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return table
	}
	defer windows.CloseHandle(snapshot)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err := windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		process, openErr := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, entry.ProcessID)
		if openErr != nil {
			continue
		}
		buffer := make([]uint16, 1024)
		size := uint32(len(buffer))
		queryErr := windows.QueryFullProcessImageName(process, 0, &buffer[0], &size)
		windows.CloseHandle(process)
		if queryErr != nil {
			continue
		}
		image := windows.UTF16ToString(buffer[:size])
		if app, ok := trafficAppForImage(roots, image); ok {
			table[entry.ProcessID] = app
		}
	}
	return table
}

func (c *trafficCollector) SetRoots(roots []trafficRoot) {
	c.roots.Store(&roots)
	c.refreshPIDs()
}

func (c *trafficCollector) flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for app := 0; app < appCount; app++ {
		totals := c.counts[app].take()
		if totals.v4Up == 0 && totals.v4Down == 0 && totals.v6Up == 0 && totals.v6Down == 0 {
			continue
		}
		payload, err := json.Marshal(trafficDelta{
			App: app, V4Up: totals.v4Up, V4Down: totals.v4Down,
			V6Up: totals.v6Up, V6Down: totals.v6Down,
		})
		if err != nil {
			continue
		}
		if err := c.out.Line("TRAFFIC " + string(payload)); err != nil {
			return
		}
	}
}

func (c *trafficCollector) run() {
	defer c.wg.Done()
	c.refreshPIDs()
	ticker := time.NewTicker(trafficSamplePeriod)
	defer ticker.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-ticker.C:
			c.refreshPIDs()
			c.flush()
		}
	}
}

func (c *trafficCollector) Stop() {
	if c == nil {
		return
	}
	c.stopOnce.Do(func() {
		close(c.done)
		c.wg.Wait()
		if c.consumer != nil {
			_ = c.consumer.Stop()
		}
		if c.session != nil {
			_ = c.session.Stop()
		}
		c.flush()
	})
}
