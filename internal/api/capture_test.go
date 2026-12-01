package api

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mcs/internal/config"
	"mcs/internal/sipserver"
	"mcs/internal/store"
)

func TestCaptureAPI(t *testing.T) {
	st := store.New(nil)
	cdr := store.NewCDRStore(10)
	alarms := store.NewAlarmStore(10)
	dir := t.TempDir()
	sip, err := sipserver.New(st, sipserver.NewAuthenticator("mcs", "test"), cdr, alarms, sipserver.Options{
		Domain: "mcs.local", Advertise: "127.0.0.1:15060", DataDir: dir,
		Alarm: config.AlarmConfig{Number: "8000"},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer sip.Close()
	ts := httptest.NewServer(New(st, cdr, alarms, sip, dir, "test").Handler())
	defer ts.Close()

	res, err := http.Post(ts.URL+"/api/v1/capture/start", "application/json", strings.NewReader(`{"duration_s":5,"max_mb":1}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("start status = %d", res.StatusCode)
	}
	res, err = http.Get(ts.URL + "/api/v1/capture")
	if err != nil {
		t.Fatal(err)
	}
	var view struct {
		Status sipserver.CaptureStatus `json:"status"`
		Items  []sipserver.CaptureFile `json:"items"`
	}
	if err := json.NewDecoder(res.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if !view.Status.Active || view.Status.Name == "" {
		t.Fatalf("capture status = %+v", view.Status)
	}
	name := view.Status.Name

	res, err = http.Post(ts.URL+"/api/v1/capture/stop", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("stop status = %d", res.StatusCode)
	}

	res, err = http.Get(ts.URL + "/api/v1/capture/files/" + name)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || len(body) < 24 || binary.LittleEndian.Uint32(body[:4]) != 0xa1b2c3d4 {
		t.Fatalf("download status=%d len=%d", res.StatusCode, len(body))
	}
}
