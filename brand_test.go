package main

import (
	"strings"
	"testing"
)

func TestDashboardUsesHexisBrand(t *testing.T) {
	if dashboardTitle != "Hexis" {
		t.Fatalf("window title = %q, want Hexis", dashboardTitle)
	}
	if !strings.Contains(dashboardPage, "<title>Hexis</title>") {
		t.Error("dashboard document title does not use the new name")
	}
	for _, previous := range []string{"IPv6 媒体助手", "六路", "Liulu", "一路顺六", "YiluShunliu"} {
		if strings.Contains(dashboardPage, previous) {
			t.Errorf("dashboard still contains the previous name %q", previous)
		}
	}
	if strings.Count(dashboardPage, "__BRAND_MARK__") != 1 {
		t.Error("dashboard must embed the brand mark exactly once")
	}
	if strings.Contains(dashboardPage, "先走 IPv6，是一种习惯") {
		t.Error("dashboard still shows the removed brand tagline")
	}
	if !strings.Contains(string(dashboardBrandMark), `<svg`) ||
		!strings.Contains(string(dashboardBrandMark), `aria-labelledby="title desc"`) ||
		!strings.Contains(string(dashboardBrandMark), `<title id="title">Hexis</title>`) {
		t.Error("embedded brand mark is not the accessible SVG source")
	}
}
