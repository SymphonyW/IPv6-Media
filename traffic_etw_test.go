package main

import (
	"encoding/binary"
	"net/netip"
	"testing"
)

func trafficPayloadForTest(eventID uint16, pid, size uint32, remote []byte, upload bool) []byte {
	addressLength := 4
	if eventID >= 26 && eventID <= 34 || eventID >= 58 {
		addressLength = 16
	}
	length := 8 + 2*addressLength
	data := make([]byte, length)
	binary.LittleEndian.PutUint32(data[0:4], pid)
	binary.LittleEndian.PutUint32(data[4:8], size)
	offset := 8
	if !upload {
		offset += addressLength
	}
	copy(data[offset:offset+addressLength], remote)
	return data
}

func trafficAddressForTest(t *testing.T, value string) []byte {
	t.Helper()
	address := netip.MustParseAddr(value)
	if address.Is4() {
		bytes := address.As4()
		return bytes[:]
	}
	bytes := address.As16()
	return bytes[:]
}

func TestDecodeTrafficRecordFamiliesAndDirections(t *testing.T) {
	for _, tt := range []struct {
		name    string
		eventID uint16
		remote  string
		upload  bool
		ipv6    bool
	}{
		{name: "TCPv4 send", eventID: 10, remote: "8.8.8.8", upload: true},
		{name: "TCPv4 receive", eventID: 11, remote: "8.8.4.4"},
		{name: "TCPv6 send", eventID: 26, remote: "2001:4860:4860::8888", upload: true, ipv6: true},
		{name: "TCPv6 receive", eventID: 27, remote: "2001:4860:4860::8844", ipv6: true},
		{name: "UDPv4 send", eventID: 42, remote: "8.8.8.8", upload: true},
		{name: "UDPv4 receive", eventID: 43, remote: "8.8.4.4"},
		{name: "UDPv6 send", eventID: 58, remote: "2001:4860:4860::8888", upload: true, ipv6: true},
		{name: "UDPv6 receive", eventID: 59, remote: "2001:4860:4860::8844", ipv6: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			payload := trafficPayloadForTest(tt.eventID, 1234, 8192, trafficAddressForTest(t, tt.remote), tt.upload)
			record, ok := decodeTrafficRecord(tt.eventID, payload)
			if !ok {
				t.Fatal("valid record was rejected")
			}
			if record.PID != 1234 || record.Size != 8192 || record.IPv6 != tt.ipv6 || record.Upload != tt.upload {
				t.Fatalf("decoded record = %+v", record)
			}
		})
	}
}

func TestDecodeTrafficRecordRejectsLoopbackAndInvalidPayloads(t *testing.T) {
	for _, tt := range []struct {
		name    string
		eventID uint16
		remote  string
		upload  bool
	}{
		{name: "TCPv4 loopback send", eventID: 10, remote: "127.0.0.1", upload: true},
		{name: "TCPv4 loopback receive", eventID: 11, remote: "127.0.0.1"},
		{name: "TCPv6 loopback send", eventID: 26, remote: "::1", upload: true},
		{name: "TCPv6 loopback receive", eventID: 27, remote: "::1"},
		{name: "UDPv4 loopback send", eventID: 42, remote: "127.0.0.1", upload: true},
		{name: "UDPv6 loopback receive", eventID: 59, remote: "::1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			payload := trafficPayloadForTest(tt.eventID, 1234, 8192, trafficAddressForTest(t, tt.remote), tt.upload)
			if _, ok := decodeTrafficRecord(tt.eventID, payload); ok {
				t.Fatal("loopback leg was counted")
			}
		})
	}

	valid := trafficPayloadForTest(11, 1234, 8192, trafficAddressForTest(t, "8.8.8.8"), false)
	if _, ok := decodeTrafficRecord(12, valid); ok {
		t.Fatal("a connect event was counted as traffic")
	}
	if _, ok := decodeTrafficRecord(11, valid[:12]); ok {
		t.Fatal("truncated payload was accepted")
	}
	zeroPID := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint32(zeroPID[0:4], 0)
	if _, ok := decodeTrafficRecord(11, zeroPID); ok {
		t.Fatal("PID zero was accepted")
	}
	zeroSize := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint32(zeroSize[4:8], 0)
	if _, ok := decodeTrafficRecord(11, zeroSize); ok {
		t.Fatal("zero-size record was accepted")
	}
}

func TestTrafficRootsMapApplicationExecutables(t *testing.T) {
	media := trafficRoots([appCount]appPolicy{policyMixed, policyMixed, policyOff}, "")
	if app, ok := trafficAppForImage(media, `D:\CloudMusic\cloudmusic.exe`); !ok || app != appNetease {
		t.Fatalf("NetEase main process mapped to app %d, %v", app, ok)
	}
	if app, ok := trafficAppForImage(media, `D:\CloudMusic\package\helper.exe`); !ok || app != appNetease {
		t.Fatalf("NetEase helper mapped to app %d, %v", app, ok)
	}
	if app, ok := trafficAppForImage(media, `D:\douyin\douyin.exe`); !ok || app != appDouyin {
		t.Fatalf("Douyin mapped to app %d, %v", app, ok)
	}
	if _, ok := trafficAppForImage(media, `D:\CloudMusic-backup\other.exe`); ok {
		t.Fatal("a sibling directory was attributed to NetEase")
	}
	wechat := trafficRoots([appCount]appPolicy{policyOff, policyOff, policyIPv6Only}, `C:\Users\example\AppData\Roaming\Tencent\xwechat\xplugin\Plugins`)
	if app, ok := trafficAppForImage(wechat, `C:\Users\example\AppData\Roaming\Tencent\xwechat\xplugin\Plugins\plugin.exe`); !ok || app != appWeChat {
		t.Fatalf("WeChat plugin mapped to app %d, %v", app, ok)
	}
	off := trafficRoots([appCount]appPolicy{policyOff, policyOff, policyOff}, "")
	if app, ok := trafficAppForImage(off, `D:\CloudMusic\cloudmusic.exe`); !ok || app != appNetease {
		t.Fatalf("disabled application lost its traffic root: app %d, %v", app, ok)
	}
	if app, ok := trafficAppForImage(off, `D:\douyin\douyin.exe`); !ok || app != appDouyin {
		t.Fatalf("disabled application lost its traffic root: app %d, %v", app, ok)
	}
	if app, ok := trafficAppForImage(off, `D:\Weixin\Weixin.exe`); !ok || app != appWeChat {
		t.Fatalf("disabled application lost its traffic root: app %d, %v", app, ok)
	}
}
