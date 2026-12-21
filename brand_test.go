package main

import (
	"strings"
	"testing"
)

func TestDashboardUsesLiuluBrand(t *testing.T) {
	if dashboardTitle != "六路" {
		t.Fatalf("window title = %q, want 六路", dashboardTitle)
	}
	if !strings.Contains(dashboardPage, "<title>六路</title>") {
		t.Error("dashboard document title does not use the new name")
	}
	if strings.Contains(dashboardPage, "IPv6 媒体助手") {
		t.Error("dashboard still contains the previous name")
	}
	if strings.Count(dashboardPage, "__BRAND_MARK__") != 1 {
		t.Error("dashboard must embed the brand mark exactly once")
	}
	if !strings.Contains(string(dashboardBrandMark), `<svg`) ||
		!strings.Contains(string(dashboardBrandMark), `aria-labelledby="title desc"`) {
		t.Error("embedded brand mark is not the accessible SVG source")
	}
}
