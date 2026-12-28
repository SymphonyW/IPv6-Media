package main

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/0xrawsec/golang-etw/etw"
)

// liveTrafficCollector consumes the Kernel-Network ETW session directly in
// the dashboard process. The elevated worker owns the session; any process
// allowed to read it can attach independently. Keeping consumption here means
// statistics do not depend on the worker's firewall policy updates or its
// control-channel traffic flushing.
type liveTrafficCollector struct {
	monitor *trafficMonitor
	roots   []trafficRoot
	pids    atomic.Pointer[map[uint32]int]

	consumer *etw.Consumer
	done     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
	failed   atomic.Pointer[error]
}

func newLiveTrafficCollector(monitor *trafficMonitor, roots []trafficRoot) *liveTrafficCollector {
	return &liveTrafficCollector{monitor: monitor, roots: roots, done: make(chan struct{})}
}

func (c *liveTrafficCollector) Start() error {
	table := scanTrafficProcesses(c.roots)
	c.pids.Store(&table)
	consumer := etw.NewRealTimeConsumer(context.Background())
	consumer.FromTraceNames("Hexis-Network")
	consumer.EventRecordCallback = c.handleRecord
	if err := consumer.Start(); err != nil {
		return err
	}
	c.consumer = consumer
	c.wg.Add(1)
	go c.run()
	return nil
}

func (c *liveTrafficCollector) handleRecord(record *etw.EventRecord) bool {
	if record.UserData == 0 || record.UserDataLength == 0 {
		return false
	}
	base := uintptr(unsafe.Pointer(record))
	if record.UserData < base {
		return false
	}
	payload := unsafe.Slice((*byte)(unsafe.Add(unsafe.Pointer(record), record.UserData-base)),
		int(record.UserDataLength))
	decoded, ok := decodeTrafficRecord(record.EventHeader.EventDescriptor.Id, payload)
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
	delta := trafficDelta{App: app}
	switch {
	case !decoded.IPv6 && decoded.Upload:
		delta.V4Up = uint64(decoded.Size)
	case !decoded.IPv6:
		delta.V4Down = uint64(decoded.Size)
	case decoded.Upload:
		delta.V6Up = uint64(decoded.Size)
	default:
		delta.V6Down = uint64(decoded.Size)
	}
	c.monitor.addDelta(delta)
	return false
}

func (c *liveTrafficCollector) run() {
	defer c.wg.Done()
	ticker := time.NewTicker(trafficSamplePeriod)
	defer ticker.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-ticker.C:
			table := scanTrafficProcesses(c.roots)
			c.pids.Store(&table)
			if err := c.consumer.Err(); err != nil {
				message := fmt.Errorf("流量统计读取已停止：%w", err)
				c.failed.Store(&message)
				return
			}
		}
	}
}

func (c *liveTrafficCollector) Err() error {
	if c == nil {
		return nil
	}
	if err := c.failed.Load(); err != nil {
		return *err
	}
	return nil
}

func (c *liveTrafficCollector) Stop() {
	if c == nil {
		return
	}
	c.stopOnce.Do(func() {
		close(c.done)
		c.wg.Wait()
		if c.consumer != nil {
			_ = c.consumer.Stop()
		}
	})
}
