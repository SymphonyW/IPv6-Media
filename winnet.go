package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	afInet                  = 2
	tcpTableOwnerPIDAll     = 5
	mibTCPStateDeleteTCB    = 12
	errorInsufficientBuffer = 122
	mibTCPRowOwnerPIDSize   = 24
)

var (
	iphlpapi                = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetExtendedTCPTable = iphlpapi.NewProc("GetExtendedTcpTable")
	procSetTCPEntry         = iphlpapi.NewProc("SetTcpEntry")
)

type mibTCPRowOwnerPID struct {
	State      uint32
	LocalAddr  uint32
	LocalPort  uint32
	RemoteAddr uint32
	RemotePort uint32
	OwningPID  uint32
}

// closeTCPv4Connections ends active IPv4 TCP connections owned by the given
// processes. Windows firewall rules only gate new ALE connections, so a
// connection opened before its application's IPv4 switch was turned off would
// otherwise keep carrying IPv4 traffic.
func closeTCPv4Connections(pids map[uint32]int) int {
	if len(pids) == 0 {
		return 0
	}
	var size uint32
	ret, _, _ := procGetExtendedTCPTable.Call(0, uintptr(unsafe.Pointer(&size)),
		0, afInet, tcpTableOwnerPIDAll, 0)
	if ret != errorInsufficientBuffer || size == 0 {
		return 0
	}
	table := make([]byte, size)
	ret, _, _ = procGetExtendedTCPTable.Call(uintptr(unsafe.Pointer(&table[0])),
		uintptr(unsafe.Pointer(&size)), 0, afInet, tcpTableOwnerPIDAll, 0)
	if ret != 0 || len(table) < int(mibTCPRowOwnerPIDSize)+4 {
		return 0
	}
	count := *(*uint32)(unsafe.Pointer(&table[0]))
	closed := 0
	for index := uint32(0); index < count; index++ {
		offset := 4 + int(index)*mibTCPRowOwnerPIDSize
		if offset+mibTCPRowOwnerPIDSize > len(table) {
			break
		}
		row := (*mibTCPRowOwnerPID)(unsafe.Pointer(&table[offset]))
		if _, tracked := pids[row.OwningPID]; !tracked {
			continue
		}
		// LISTEN rows have no remote connection and cannot be torn down with
		// SetTcpEntry. CLOSED/TIME_WAIT entries belong to the kernel's normal
		// teardown and are ignored as well.
		if row.State <= 2 || row.State >= 11 {
			continue
		}
		row.State = mibTCPStateDeleteTCB
		result, _, _ := procSetTCPEntry.Call(uintptr(unsafe.Pointer(row)))
		if result == 0 {
			closed++
		}
	}
	return closed
}

func closeDisallowedIPv4(policies [appCount]appPolicy, wechatPlugins string) int {
	allRoots := trafficRoots(policies, wechatPlugins)
	var roots []trafficRoot
	for _, root := range allRoots {
		if policies[root.app] == policyIPv6Only {
			roots = append(roots, root)
		}
	}
	if len(roots) == 0 {
		return 0
	}
	return closeTCPv4Connections(scanTrafficProcesses(roots))
}
