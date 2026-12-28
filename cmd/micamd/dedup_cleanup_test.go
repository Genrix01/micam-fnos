package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidCleanupDays(t *testing.T) {
	valid := []string{"all", "0", "1", "7", "18", "365", "36500"}
	for _, v := range valid {
		if !validCleanupDays(v) {
			t.Fatalf("expected validCleanupDays(%q) = true", v)
		}
	}
	invalid := []string{"", "-1", "abc", "07", "36501", "7.5", " 7"}
	for _, v := range invalid {
		if validCleanupDays(v) {
			t.Fatalf("expected validCleanupDays(%q) = false", v)
		}
	}
}

func TestDualLensSameSecondFilesNotDedupedInDatesAndList(t *testing.T) {
	s, _ := newTestServer(t)
	date := "2026-12-20"
	fileName := "20261220_100000.mkv"

	makeRecFile(t, s.recRoot(), "CW500双摄版", date, fileName, 1024, 2*time.Hour)
	makeRecFile(t, s.recRoot(), "CW500双摄版_副摄", date, fileName, 1024, 2*time.Hour)

	// 1. handleRecDates 必须同时计入主摄与副摄的同名文件（Count == 2）
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/recordings/dates", nil)
	s.handleRecDates(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("handleRecDates status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var datesResp struct {
		Dates []struct {
			Date  string `json:"date"`
			Count int    `json:"count"`
		} `json:"dates"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &datesResp); err != nil {
		t.Fatal(err)
	}
	if len(datesResp.Dates) != 1 || datesResp.Dates[0].Count != 2 {
		t.Fatalf("expected 1 date with count=2, got %+v", datesResp.Dates)
	}

	// 2. handleRecList(name="") 必须返回主摄与副摄两条记录
	rr2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/api/recordings/list?date="+date, nil)
	s.handleRecList(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("handleRecList status = %d, body = %s", rr2.Code, rr2.Body.String())
	}
	var listResp struct {
		Count int           `json:"count"`
		Files []recFileInfo `json:"files"`
	}
	if err := json.Unmarshal(rr2.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if listResp.Count != 2 || len(listResp.Files) != 2 {
		t.Fatalf("expected 2 files across dual lenses, got count=%d files=%+v", listResp.Count, listResp.Files)
	}
}

func TestHandleCleanupValidationAndExecution(t *testing.T) {
	pool1 := filepath.Join(t.TempDir(), "pool1")
	pool2 := filepath.Join(t.TempDir(), "pool2")
	_ = os.MkdirAll(pool1, 0o755)
	_ = os.MkdirAll(pool2, 0o755)

	s, _ := newTestServer(t, pool1, pool2)
	s.cfg.RecordKeepDays = 18

	oldFile1 := makeRecFile(t, pool1, "CW500", "2026-11-01", "20261101_000000.mkv", 2048, 20*24*time.Hour)
	oldFile2 := makeRecFile(t, pool2, "CW500", "2026-11-01", "20261101_010000.mkv", 2048, 20*24*time.Hour)

	// 1. 非法预览参数应返回 400
	badPreviews := []string{
		"/api/storage/cleanup-preview?days=invalid",
		"/api/storage/cleanup-preview?days=-5",
		"/api/storage/cleanup-preview?allPools=notabool",
	}
	for _, u := range badPreviews {
		rr := httptest.NewRecorder()
		s.handleCleanupPreview(rr, httptest.NewRequest(http.MethodGet, u, nil))
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d (%s)", u, rr.Code, rr.Body.String())
		}
	}

	// 2. allPools=false 必须只预览主池（fileCount=1），并默认返回 cfg.RecordKeepDays=18
	rrPrev := httptest.NewRecorder()
	s.handleCleanupPreview(rrPrev, httptest.NewRequest(http.MethodGet, "/api/storage/cleanup-preview?allPools=false", nil))
	if rrPrev.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid preview, got %d (%s)", rrPrev.Code, rrPrev.Body.String())
	}
	var prevResp struct {
		KeepDays  int `json:"keepDays"`
		FileCount int `json:"fileCount"`
	}
	if err := json.Unmarshal(rrPrev.Body.Bytes(), &prevResp); err != nil {
		t.Fatal(err)
	}
	if prevResp.KeepDays != 18 || prevResp.FileCount != 1 {
		t.Fatalf("expected keepDays=18 fileCount=1 (pool1 only), got %+v", prevResp)
	}

	// 3. allPools=true 预览全部存储池（fileCount=2）
	rrPrevAll := httptest.NewRecorder()
	s.handleCleanupPreview(rrPrevAll, httptest.NewRequest(http.MethodGet, "/api/storage/cleanup-preview?allPools=true", nil))
	if rrPrevAll.Code != http.StatusOK {
		t.Fatalf("expected 200 for allPools=true, got %d", rrPrevAll.Code)
	}
	var prevAllResp struct {
		FileCount int `json:"fileCount"`
	}
	if err := json.Unmarshal(rrPrevAll.Body.Bytes(), &prevAllResp); err != nil {
		t.Fatal(err)
	}
	if prevAllResp.FileCount != 2 {
		t.Fatalf("expected fileCount=2 across both pools, got %+v", prevAllResp)
	}

	// 4. 非法清理 POST 请求必须返回 400，且不得删除任何录像
	badBodies := []string{
		``,
		`{}`,
		`{"days":"bad"}`,
		`{"days":"7","keepDays":14}`,
		`{"days":"7","unknownField":true}`,
		`{"days":"7"}{"extra":1}`,
	}
	for _, body := range badBodies {
		rr := httptest.NewRecorder()
		s.handleRecordCleanup(rr, httptest.NewRequest(http.MethodPost, "/api/recordings/cleanup", strings.NewReader(body)))
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for body %q, got %d (%s)", body, rr.Code, rr.Body.String())
		}
		if _, err := os.Stat(oldFile1); err != nil {
			t.Fatalf("oldFile1 should NOT be deleted on invalid body %q: %v", body, err)
		}
	}

	// 5. 合法清理 POST 请求（allPools=false）应只删 pool1，保留 pool2，且 failed=0
	rrOK := httptest.NewRecorder()
	s.handleRecordCleanup(rrOK, httptest.NewRequest(http.MethodPost, "/api/recordings/cleanup", strings.NewReader(`{"days":"7","allPools":false}`)))
	if rrOK.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid cleanup, got %d (%s)", rrOK.Code, rrOK.Body.String())
	}
	var okResp struct {
		OK      bool `json:"ok"`
		Deleted int  `json:"deleted"`
		Failed  int  `json:"failed"`
	}
	if err := json.Unmarshal(rrOK.Body.Bytes(), &okResp); err != nil {
		t.Fatal(err)
	}
	if !okResp.OK || okResp.Deleted != 1 || okResp.Failed != 0 {
		t.Fatalf("unexpected cleanup response: %+v", okResp)
	}
	if _, err := os.Stat(oldFile1); !os.IsNotExist(err) {
		t.Fatalf("expected oldFile1 to be deleted, stat err=%v", err)
	}
	if _, err := os.Stat(oldFile2); err != nil {
		t.Fatalf("expected oldFile2 in pool2 to remain untouched, err=%v", err)
	}
}
