// Copyright 2017-2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"golang.org/x/net/websocket"

	emupb "github.com/sandia-minimega/minimega/v2/internal/android/emupb"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/emptypb"
)

// fakeEmulatorServer plays the emulator. It records the input events.
type fakeEmulatorServer struct {
	emupb.UnimplementedEmulatorControllerServer

	// err, if set, is the result of each call that is not a stream
	err error
	// noImage makes screenshots empty
	noImage bool
	// hang makes key events and the end of the wheel stream wait for the client
	hang bool
	// noWheel makes the emulator read no wheel event
	noWheel bool
	// frames is the display: the stream ends when it closes
	frames chan []byte

	mu     sync.Mutex
	events []proto.Message
}

func (s *fakeEmulatorServer) record(m proto.Message) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.events = append(s.events, m)
	return &emptypb.Empty{}, s.err
}

func (s *fakeEmulatorServer) got() []proto.Message {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.events)
}

func (s *fakeEmulatorServer) SendMouse(_ context.Context, m *emupb.MouseEvent) (*emptypb.Empty, error) {
	return s.record(m)
}

func (s *fakeEmulatorServer) SendTouch(_ context.Context, m *emupb.TouchEvent) (*emptypb.Empty, error) {
	return s.record(m)
}

func (s *fakeEmulatorServer) SendKey(ctx context.Context, m *emupb.KeyboardEvent) (*emptypb.Empty, error) {
	if s.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.record(m)
}

func (s *fakeEmulatorServer) InjectWheel(stream emupb.EmulatorController_InjectWheelServer) error {
	if s.noWheel {
		<-stream.Context().Done()
		return stream.Context().Err()
	}
	for {
		m, err := stream.Recv()
		if err == io.EOF {
			break
		} else if err != nil {
			return err
		}
		s.record(m)
	}
	if s.hang {
		<-stream.Context().Done()
	}
	return stream.SendAndClose(&emptypb.Empty{})
}

func (s *fakeEmulatorServer) StreamScreenshot(_ *emupb.ImageFormat, stream emupb.EmulatorController_StreamScreenshotServer) error {
	for {
		select {
		case frame, ok := <-s.frames:
			if !ok {
				return nil
			}
			if err := stream.Send(&emupb.Image{Image: frame}); err != nil {
				return err
			}
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
}

func (s *fakeEmulatorServer) GetStatus(_ context.Context, _ *emptypb.Empty) (*emupb.EmulatorStatus, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &emupb.EmulatorStatus{
		Version: "fake-grpc",
		Uptime:  123,
		Booted:  true,
		PlatformConfig: map[string]string{
			"hw.lcd.width":  "1080",
			"hw.lcd.height": "1920",
		},
	}, nil
}

func (s *fakeEmulatorServer) SetPhysicalModel(_ context.Context, m *emupb.PhysicalModelValue) (*emptypb.Empty, error) {
	return s.record(m)
}

func (s *fakeEmulatorServer) SetGps(_ context.Context, m *emupb.GpsState) (*emptypb.Empty, error) {
	return s.record(m)
}

func (s *fakeEmulatorServer) GetScreenshot(_ context.Context, _ *emupb.ImageFormat) (*emupb.Image, error) {
	if s.err != nil || s.noImage {
		return &emupb.Image{}, s.err
	}
	return &emupb.Image{Image: []byte("fake-png-data")}, nil
}

func setupFakeGRPC(t *testing.T) *fakeEmulatorServer {
	t.Helper()

	emulator := &fakeEmulatorServer{frames: make(chan []byte)}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := grpc.NewServer()
	emupb.RegisterEmulatorControllerServer(grpcServer, emulator)
	go grpcServer.Serve(lis)
	t.Cleanup(grpcServer.Stop)

	host, portStr, _ := net.SplitHostPort(lis.Addr().String())
	port, _ := strconv.Atoi(portStr)

	oldGRPC := resolveAndroidGRPC
	t.Cleanup(func() { resolveAndroidGRPC = oldGRPC })
	resolveAndroidGRPC = func(r *http.Request, name string) (string, int, error) {
		return host, port, nil
	}

	oldRunTabular := runTabularFunc
	t.Cleanup(func() { runTabularFunc = oldRunTabular })
	runTabularFunc = fakeVM(map[string]string{"type": "android"})

	return emulator
}

// TestVmHandlerAndroidDispatch tests the complete flow through vmHandler
// using a fake gRPC server (status uses gRPC directly).
func TestVmHandlerAndroidDispatch(t *testing.T) {
	setupFakeGRPC(t)

	req := httptest.NewRequest("GET", "/vm/android1/android/api/v1/emulator/status", nil)
	w := httptest.NewRecorder()

	vmHandler(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("got status %d, want %d; body=%q", w.Code, http.StatusOK, w.Body.String())
	}

	var resp map[string]interface{}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if resp["version"] != "fake-grpc" {
		t.Errorf("got version %v, want fake-grpc", resp["version"])
	}
}

// TestConnectHandlerAndroidServesAndroidHTML tests Android connect route
func TestConnectHandlerAndroidServesAndroidHTML(t *testing.T) {
	oldRunTabularFunc := runTabularFunc
	defer func() { runTabularFunc = oldRunTabularFunc }()

	runTabularFunc = fakeVM(map[string]string{"host": "test-host", "type": "android", "vnc_port": "", "console_port": ""})

	oldRoot := *f_root
	defer func() { *f_root = oldRoot }()

	tmp := t.TempDir()
	*f_root = tmp

	if err := os.WriteFile(filepath.Join(tmp, "android.html"), []byte("android page"), 0644); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("GET", "/vm/android1/connect/", nil)
	w := httptest.NewRecorder()

	connectHandler(w, req, "android1")

	if w.Code != http.StatusOK {
		t.Fatalf("got status %d, want %d; body=%q", w.Code, http.StatusOK, w.Body.String())
	}

	if !strings.Contains(w.Body.String(), "android page") {
		t.Fatalf("expected android page body, got %q", w.Body.String())
	}
}

// TestConnectHandlerAndroidWebSocketReturns404 tests Android /connect/ws
func TestConnectHandlerAndroidWebSocketReturns404(t *testing.T) {
	oldRunTabularFunc := runTabularFunc
	defer func() { runTabularFunc = oldRunTabularFunc }()

	runTabularFunc = fakeVM(map[string]string{"host": "test-host", "type": "android"})

	req := httptest.NewRequest("GET", "/vm/android1/connect/ws", nil)
	w := httptest.NewRecorder()

	connectHandler(w, req, "android1")

	if w.Code != http.StatusNotFound {
		t.Fatalf("got status %d, want %d", w.Code, http.StatusNotFound)
	}
}

// TestAndroidHTMLContract tests that android.html contains required elements
func TestAndroidHTMLContract(t *testing.T) {
	paths := []string{
		"../../web/android.html",
		"../web/android.html",
		"web/android.html",
	}

	var htmlPath string
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			htmlPath = p
			break
		}
	}

	if htmlPath == "" {
		testenv.Skipf(t, "android.html not found")
	}

	content, err := os.ReadFile(htmlPath)
	if err != nil {
		t.Fatalf("Failed to read android.html: %v", err)
	}

	htmlContent := string(content)

	if !strings.Contains(htmlContent, "/js/android-display.js") {
		t.Error("android.html missing required script: /js/android-display.js")
	}

	if !strings.Contains(htmlContent, "/css/minimega.css") {
		t.Error("android.html missing required stylesheet: /css/minimega.css")
	}

	requiredIDs := []string{
		"android-display",
		"display-status",
		"android-input-surface",
		"hw-btn-home",
		"hw-btn-landscape",
	}

	for _, id := range requiredIDs {
		if !strings.Contains(htmlContent, `id="`+id+`"`) {
			t.Errorf("android.html missing required element with id=%s", id)
		}
	}

	if strings.Contains(htmlContent, "onclick=") {
		t.Error("android.html should not contain inline onclick handlers")
	}
}

// TestAndroidHandlerGPSWrongMethod tests that GPS endpoint returns 405 for non-POST methods
func TestAndroidHandlerGPSWrongMethod(t *testing.T) {
	oldRunTabularFunc := runTabularFunc
	defer func() { runTabularFunc = oldRunTabularFunc }()

	runTabularFunc = fakeVM(map[string]string{"type": "android"})

	req := httptest.NewRequest("GET", "/vm/android1/android/api/v1/emulator/gps", nil)
	w := httptest.NewRecorder()
	androidHandler(w, req, "android1", []string{"api", "v1", "emulator", "gps"})

	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GPS wrong method: got status %d, want %d", w.Code, http.StatusMethodNotAllowed)
	}

	if w.Header().Get("Allow") != http.MethodPost {
		t.Errorf("GPS wrong method: got Allow %v, want %v", w.Header().Get("Allow"), http.MethodPost)
	}
}

// TestAndroidHandlerNonAndroidVM tests that non-Android VMs return 404
func TestAndroidHandlerNonAndroidVM(t *testing.T) {
	oldRunTabularFunc := runTabularFunc
	defer func() { runTabularFunc = oldRunTabularFunc }()

	runTabularFunc = fakeVM(map[string]string{"type": "kvm"})

	req := httptest.NewRequest("GET", "/vm/nonandroid/android/api/v1/emulator/status", nil)
	w := httptest.NewRecorder()
	androidHandler(w, req, "nonandroid", []string{"api", "v1", "emulator", "status"})

	if w.Code != http.StatusNotFound {
		t.Errorf("Non-Android VM: got status %d, want %d", w.Code, http.StatusNotFound)
	}
}

// TestAndroidHandlerInvalidVM tests that invalid VM names return 404
func TestAndroidHandlerInvalidVM(t *testing.T) {
	oldRunTabularFunc := runTabularFunc
	defer func() { runTabularFunc = oldRunTabularFunc }()

	runTabularFunc = func(cmd *Command) ([]map[string]string, error) {
		return []map[string]string{}, nil
	}

	req := httptest.NewRequest("GET", "/vm/invalid/android/api/v1/emulator/status", nil)
	w := httptest.NewRecorder()
	androidHandler(w, req, "invalid", []string{"api", "v1", "emulator", "status"})

	if w.Code != http.StatusNotFound {
		t.Errorf("Invalid VM: got status %d, want %d", w.Code, http.StatusNotFound)
	}
}

// TestConnectHandlerUnknownVMTypeReturns404 tests unknown VM type handling
func TestConnectHandlerUnknownVMTypeReturns404(t *testing.T) {
	oldRunTabularFunc := runTabularFunc
	defer func() { runTabularFunc = oldRunTabularFunc }()

	runTabularFunc = fakeVM(map[string]string{
		"host": "test-host",
		"type": "weird",
	})

	req := httptest.NewRequest("GET", "/vm/weird/connect/", nil)
	w := httptest.NewRecorder()

	connectHandler(w, req, "weird")

	if w.Code != http.StatusNotFound {
		t.Fatalf("got status %d, want %d", w.Code, http.StatusNotFound)
	}
}

func TestAndroidRotationHandlerWrongMethod(t *testing.T) {
	setupFakeGRPC(t)

	req := httptest.NewRequest("GET", "/vm/android1/android/api/v1/emulator/rotation", nil)
	w := httptest.NewRecorder()
	androidHandler(w, req, "android1", []string{"api", "v1", "emulator", "rotation"})

	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("got status %d, want %d", w.Code, http.StatusMethodNotAllowed)
	}
	if w.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("got Allow %q, want %q", w.Header().Get("Allow"), http.MethodPost)
	}
}

func TestAndroidRotationHandlerBadBody(t *testing.T) {
	setupFakeGRPC(t)

	body := strings.NewReader(`{invalid`)
	req := httptest.NewRequest("POST", "/vm/android1/android/api/v1/emulator/rotation", body)
	w := httptest.NewRecorder()
	androidHandler(w, req, "android1", []string{"api", "v1", "emulator", "rotation"})

	if w.Code != http.StatusBadRequest {
		t.Fatalf("got status %d, want %d", w.Code, http.StatusBadRequest)
	}
}

func TestAndroidGPSHandlerBadBody(t *testing.T) {
	setupFakeGRPC(t)

	body := strings.NewReader(`not json`)
	req := httptest.NewRequest("POST", "/vm/android1/android/api/v1/emulator/gps", body)
	w := httptest.NewRecorder()
	androidHandler(w, req, "android1", []string{"api", "v1", "emulator", "gps"})

	if w.Code != http.StatusBadRequest {
		t.Fatalf("got status %d, want %d", w.Code, http.StatusBadRequest)
	}
}

func TestAndroidStatusWrongMethod(t *testing.T) {
	setupFakeGRPC(t)

	req := httptest.NewRequest("POST", "/vm/android1/android/api/v1/emulator/status", nil)
	w := httptest.NewRecorder()
	androidHandler(w, req, "android1", []string{"api", "v1", "emulator", "status"})

	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("got status %d, want %d", w.Code, http.StatusMethodNotAllowed)
	}
	if w.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("got Allow %q, want %q", w.Header().Get("Allow"), http.MethodGet)
	}
}

func TestAndroidHandlerUnknownRoute(t *testing.T) {
	setupFakeGRPC(t)

	req := httptest.NewRequest("GET", "/vm/android1/android/api/v1/emulator/nonexistent", nil)
	w := httptest.NewRecorder()
	androidHandler(w, req, "android1", []string{"api", "v1", "emulator", "nonexistent"})

	if w.Code != http.StatusNotFound {
		t.Fatalf("got status %d, want %d", w.Code, http.StatusNotFound)
	}
}

func TestAndroidHandlerEmptyFields(t *testing.T) {
	setupFakeGRPC(t)

	req := httptest.NewRequest("GET", "/vm/android1/android/", nil)
	w := httptest.NewRecorder()
	androidHandler(w, req, "android1", []string{})

	if w.Code != http.StatusNotFound {
		t.Fatalf("got status %d, want %d", w.Code, http.StatusNotFound)
	}
}

// dialDisplay opens the display websocket of an Android VM. The channel closes
// when the handler returns.
func dialDisplay(t *testing.T) (*websocket.Conn, <-chan struct{}) {
	t.Helper()

	handled := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handled)
		vmHandler(w, r)
	}))
	t.Cleanup(srv.Close)

	ws, err := websocket.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/vm/a1/android/display/ws", "", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	ws.SetDeadline(time.Now().Add(20 * time.Second))

	return ws, handled
}

func setInputTimeout(t *testing.T, d time.Duration) {
	old := androidInputTimeout
	androidInputTimeout = d
	t.Cleanup(func() { androidInputTimeout = old })
}

func TestAndroidDisplay(t *testing.T) {
	emulator := setupFakeGRPC(t)
	ws, handled := dialDisplay(t)

	// an empty frame is not sent
	for _, frame := range []string{"one", "", "two"} {
		emulator.frames <- []byte(frame)
	}
	for _, want := range []string{"one", "two"} {
		var got []byte
		if err := websocket.Message.Receive(ws, &got); err != nil || string(got) != want {
			t.Fatalf("frame = %q, %v, want %q", got, err, want)
		}
	}

	for _, msg := range []string{
		`{"mouse":{"x":1,"y":2,"buttons":1,"display":3}}`,
		`{"key":{"key":"a","eventType":"keydown"}}`,
		`not JSON`,
		`{"key":{"key":"a","eventType":"keyup"}}`,
		`{"key":{"key":"b"}}`,
		`{"touch":{"touches":[{"x":1,"y":2,"identifier":3,"pressure":4}],"display":5}}`,
		`{"wheel":{"dx":1,"dy":-2,"display":3}}`,
	} {
		if err := websocket.Message.Send(ws, msg); err != nil {
			t.Fatal(err)
		}
	}

	want := []proto.Message{
		&emupb.MouseEvent{X: 1, Y: 2, Buttons: 1, Display: 3},
		&emupb.KeyboardEvent{Key: "a", EventType: emupb.KeyboardEvent_keydown},
		&emupb.KeyboardEvent{Key: "a", EventType: emupb.KeyboardEvent_keyup},
		&emupb.KeyboardEvent{Key: "b", EventType: emupb.KeyboardEvent_keypress},
		&emupb.TouchEvent{Touches: []*emupb.Touch{{X: 1, Y: 2, Identifier: 3, Pressure: 4}}, Display: 5},
		&emupb.WheelEvent{Dx: 1, Dy: -2, Display: 3},
	}
	polltest.Until(t, "the emulator gets each event", func() bool { return len(emulator.got()) >= len(want) })
	if diff := cmp.Diff(want, emulator.got(), protocmp.Transform()); diff != "" {
		t.Errorf("events (-want +got):\n%v", diff)
	}

	ws.Close()
	polltest.Within(t, "the end of the handler", func() { <-handled })
}

// When the emulator ended the stream, the websocket stayed open, and the browser
// showed the last frame.
func TestAndroidDisplayEmulatorEnds(t *testing.T) {
	emulator := setupFakeGRPC(t)
	ws, handled := dialDisplay(t)

	close(emulator.frames)
	if _, err := ws.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("read of the websocket = %v, want EOF", err)
	}
	polltest.Within(t, "the end of the handler", func() { <-handled })
}

// An emulator that did not answer a key event blocked each later event, and the
// handler did not end with the websocket.
func TestAndroidDisplayEmulatorHangs(t *testing.T) {
	setInputTimeout(t, 50*time.Millisecond)
	emulator := setupFakeGRPC(t)
	emulator.hang = true
	ws, handled := dialDisplay(t)

	for _, msg := range []string{`{"key":{"key":"a"}}`, `{"mouse":{"x":1}}`} {
		if err := websocket.Message.Send(ws, msg); err != nil {
			t.Fatal(err)
		}
	}
	polltest.Until(t, "the mouse event after the key event", func() bool { return len(emulator.got()) == 1 })

	ws.Close()
	polltest.Within(t, "the end of the handler", func() { <-handled })
}

// An emulator that did not read the wheel events blocked the handler forever, also
// after the browser left.
func TestAndroidDisplayWheelHangs(t *testing.T) {
	setInputTimeout(t, 50*time.Millisecond)
	emulator := setupFakeGRPC(t)
	emulator.noWheel = true
	ws, handled := dialDisplay(t)

	// more than the send window of the wheel stream. The handler closes the
	// websocket when an event takes too long.
	for range 20000 {
		if websocket.Message.Send(ws, `{"wheel":{"dx":-1,"dy":-1,"display":-1}}`) != nil {
			break
		}
	}
	polltest.Within(t, "the end of the handler", func() { <-handled })
}

// TestAndroidErrors checks the result when the emulator or its address fails.
func TestAndroidErrors(t *testing.T) {
	routes := []struct{ method, name, body, want string }{
		{"GET", "status", "", "emulator status unavailable"},
		{"POST", "rotation", "{}", "failed to set rotation"},
		{"POST", "gps", "{}", "failed to set GPS"},
	}

	check := func(t *testing.T, method, target, body, want string) {
		t.Helper()
		w := httptest.NewRecorder()
		vmHandler(w, httptest.NewRequest(method, target, strings.NewReader(body)))
		if got := strings.TrimSpace(w.Body.String()); w.Code != http.StatusBadGateway || got != want {
			t.Errorf("%v %v = %v %q, want 502 %q", method, target, w.Code, got, want)
		}
	}

	t.Run("emulator", func(t *testing.T) {
		setupFakeGRPC(t).err = errors.New("boom")
		for _, r := range routes {
			check(t, r.method, "/vm/a1/android/api/v1/emulator/"+r.name, r.body, r.want)
		}
	})
	t.Run("address", func(t *testing.T) {
		setupFakeGRPC(t)
		resolveAndroidGRPC = func(*http.Request, string) (string, int, error) { return "", 0, errors.New("no address") }
		for _, r := range routes {
			check(t, r.method, "/vm/a1/android/api/v1/emulator/"+r.name, r.body, "no address")
		}
		check(t, "GET", "/vm/a1/android/display/ws", "", "no address")
	})
	t.Run("path", func(t *testing.T) {
		setupFakeGRPC(t)
		w := httptest.NewRecorder()
		vmHandler(w, httptest.NewRequest("GET", "/vm/a1/android/api/v2/emulator/status", nil))
		if w.Code != http.StatusNotFound {
			t.Errorf("GET api/v2 = %v, want 404", w.Code)
		}
	})
}

// TestAndroidSettings checks the values that the emulator gets.
func TestAndroidSettings(t *testing.T) {
	emulator := setupFakeGRPC(t)

	for _, r := range [][2]string{
		{"rotation", `{"landscape":true}`},
		{"rotation", `{"landscape":false}`},
		{"gps", `{"latitude":37.5,"longitude":-122.25,"altitude":9}`},
	} {
		w := httptest.NewRecorder()
		vmHandler(w, httptest.NewRequest("POST", "/vm/a1/android/api/v1/emulator/"+r[0], strings.NewReader(r[1])))
		if got, want := w.Body.String(), `{"status":"success"}`; w.Code != http.StatusOK || got != want {
			t.Errorf("%v = %v %q, want 200 %q", r[0], w.Code, got, want)
		}
	}

	rotation := func(z float32) proto.Message {
		return &emupb.PhysicalModelValue{Target: emupb.PhysicalModelValue_ROTATION, Value: &emupb.ParameterValue{Data: []float32{0, 0, z}}}
	}
	want := []proto.Message{rotation(90), rotation(0), &emupb.GpsState{PassiveUpdate: true, Latitude: 37.5, Longitude: -122.25, Altitude: 9}}
	if diff := cmp.Diff(want, emulator.got(), protocmp.Transform()); diff != "" {
		t.Errorf("values (-want +got):\n%v", diff)
	}
}

func TestResolveAndroidGRPC(t *testing.T) {
	old := runTabularFunc
	t.Cleanup(func() { runTabularFunc = old })

	row := func(typ, host, port string) []map[string]string {
		return []map[string]string{{"name": "a1", "type": typ, "host": host, "android_grpc_port": port}}
	}
	for _, tc := range []struct {
		rows []map[string]string
		want string
	}{
		{row("android", "h", "8554"), ""},
		{nil, "VM a1 not found"},
		{row("kvm", "h", "1"), "VM a1 is not an Android VM"},
		{row("android", "", "1"), "host not available for VM a1"},
		{row("android", "h", ""), "android_grpc_port not configured for VM a1"},
		{row("android", "h", "0"), `invalid android_grpc_port "0" for VM a1`},
		{row("android", "h", "65536"), `invalid android_grpc_port "65536" for VM a1`},
		{row("android", "h", "x"), `invalid android_grpc_port "x" for VM a1`},
	} {
		var filters []string
		runTabularFunc = func(cmd *Command) ([]map[string]string, error) {
			filters = cmd.Filters
			return tc.rows, nil
		}

		host, port, err := resolveAndroidGRPCDefault(httptest.NewRequest("GET", "/", nil), "a1")
		if tc.want == "" {
			if host != "h" || port != 8554 || err != nil {
				t.Errorf("address = %v:%v, %v", host, port, err)
			}
		} else if err == nil || err.Error() != tc.want {
			t.Errorf("error = %v, want %v", err, tc.want)
		}
		if diff := cmp.Diff([]string{`name="a1"`}, filters); diff != "" {
			t.Errorf("filters (-want +got):\n%v", diff)
		}
	}
}

// TestScreenshot checks the screenshot route for each type of VM.
func TestScreenshot(t *testing.T) {
	const png = "fake-png-data"

	for _, tc := range []struct {
		name, vmType, query string
		resp                []miniclient.Response
		status              int
		want                string
	}{
		{"kvm", "kvm", "?size=100", []miniclient.Response{part([]byte(png), false)}, 200, png},
		{"kvm base64", "kvm", "?base64=true", []miniclient.Response{part([]byte(png), false)}, 200, "data:image/png;base64,ZmFrZS1wbmctZGF0YQ=="},
		{"kvm, two hosts", "kvm", "", []miniclient.Response{part([]byte(png), true), part([]byte("other"), false)}, 200, png},
		{"not running", "kvm", "", failure("vm not running: a1"), 404, "404 page not found\n"},
		{"error", "kvm", "", failure("boom"), 500, "unknown error\n"},
		{"no data", "kvm", "", text("ok"), 404, "404 page not found\n"},
		{"outage", "kvm", "", nil, 502, "no response from minimega\n"},
		{"outage after a host with no image", "kvm", "", []miniclient.Response{{Resp: failure("vm not running: a1")[0].Resp, More: true}}, 502, "no response from minimega\n"},
		{"outage after the image", "kvm", "", []miniclient.Response{part([]byte(png), true)}, 502, "no response from minimega\n"},
		{"container", "container", "", nil, 404, "404 page not found\n"},
		{"no such VM", "", "", nil, 404, "404 page not found\n"},
		{"android", "android", "?size=100", nil, 200, png},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupFakeGRPC(t)
			fakeMinimega(t, func(string) []miniclient.Response { return tc.resp })
			runTabularFunc = func(*Command) ([]map[string]string, error) {
				if tc.vmType == "" {
					return nil, nil
				}
				return []map[string]string{{"name": "a1", "type": tc.vmType}}, nil
			}

			w := httptest.NewRecorder()
			vmHandler(w, httptest.NewRequest("GET", "/vm/a1/screenshot.png"+tc.query, nil))
			if w.Code != tc.status || w.Body.String() != tc.want {
				t.Errorf("screenshot = %v %q, want %v %q", w.Code, w.Body.String(), tc.status, tc.want)
			}
		})
	}

	t.Run("android, outage", func(t *testing.T) {
		setupFakeGRPC(t)
		resolveAndroidGRPC = func(*http.Request, string) (string, int, error) { return "", 0, errNoResponse }

		w := httptest.NewRecorder()
		vmHandler(w, httptest.NewRequest("GET", "/vm/a1/screenshot.png", nil))
		if w.Code != http.StatusBadGateway {
			t.Errorf("screenshot = %v, want 502", w.Code)
		}
	})

	for name, set := range map[string]func(*fakeEmulatorServer){
		"android error":    func(s *fakeEmulatorServer) { s.err = errors.New("boom") },
		"android no image": func(s *fakeEmulatorServer) { s.noImage = true },
	} {
		t.Run(name, func(t *testing.T) {
			set(setupFakeGRPC(t))

			w := httptest.NewRecorder()
			vmHandler(w, httptest.NewRequest("GET", "/vm/a1/screenshot.png", nil))
			if w.Code != http.StatusNotFound {
				t.Errorf("screenshot = %v, want 404", w.Code)
			}
		})
	}
}
