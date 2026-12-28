package plex

import (
	"bytes"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/core"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/eventlog"
)

func tinyPNGBody(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{G: 0xff, A: 0xff})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func newLoopbackServer(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()

	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			t.Skipf("TCP listeners unavailable in this environment: %v", err)
		}
		t.Fatalf("listen loopback server: %v", err)
	}

	ts := httptest.NewUnstartedServer(h)
	ts.Listener = l
	ts.Start()
	return ts
}

func TestCompanion_RootReturns200(t *testing.T) {
	// Task 7.1 sanity: /resources must return 200 even without a wired-in
	// SessionManager — the resources endpoint advertises capabilities and does
	// not call into core. We pass nil here; other handlers (playMedia, etc.)
	// get a fakeCore in their own tests.
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "abc-123"}, nil)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/resources")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("status = %d", resp.StatusCode)
	}
}

func TestCompanion_OPTIONSPreflightReturns204(t *testing.T) {
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "bridge-uuid", Version: "1.2.3"}, nil)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodOptions, ts.URL+"/player/playback/playMedia", nil)
	req.Header.Set("X-Plex-Client-Identifier", "client-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusNoContent)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("Access-Control-Allow-Origin = %q, want *", got)
	}
	if got := resp.Header.Get("X-Plex-Client-Identifier"); got != "bridge-uuid" {
		t.Errorf("X-Plex-Client-Identifier = %q, want bridge-uuid", got)
	}
	if got := resp.Header.Get("X-Plex-Device-Name"); got != "MiSTer" {
		t.Errorf("X-Plex-Device-Name = %q, want MiSTer", got)
	}
	if got := resp.Header.Get("X-Plex-Product"); got != companionProduct {
		t.Errorf("X-Plex-Product = %q, want %s", got, companionProduct)
	}
	for header, want := range map[string]string{
		"X-Plex-Device":                "MiSTer",
		"X-Plex-Model":                 "MiSTer",
		"X-Plex-Protocol-Version":      "2",
		"X-Plex-Protocol-Capabilities": "timeline,playback,navigation,playqueues,provider-playback",
	} {
		if got := resp.Header.Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	allow := resp.Header.Get("Access-Control-Allow-Headers")
	for _, want := range []string{
		"X-Plex-Device",
		"X-Plex-Model",
		"X-Plex-Protocol-Version",
		"X-Plex-Protocol-Capabilities",
	} {
		if !strings.Contains(allow, want) {
			t.Errorf("Access-Control-Allow-Headers missing %q: %s", want, allow)
		}
	}
	expose := resp.Header.Get("Access-Control-Expose-Headers")
	for _, want := range []string{
		"X-Plex-Device",
		"X-Plex-Model",
		"X-Plex-Protocol-Version",
		"X-Plex-Protocol-Capabilities",
	} {
		if !strings.Contains(expose, want) {
			t.Errorf("Access-Control-Expose-Headers missing %q: %s", want, expose)
		}
	}
}

func TestCompanion_OPTIONSPreflightAllowsPrivateNetworkAccess(t *testing.T) {
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "bridge-uuid", Version: "1.2.3"}, nil)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodOptions, ts.URL+"/player/timeline/poll", nil)
	req.Header.Set("Origin", "https://app.plex.tv")
	req.Header.Set("Access-Control-Request-Method", "GET")
	req.Header.Set("Access-Control-Request-Private-Network", "true")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusNoContent)
	}
	if got := resp.Header.Get("Access-Control-Allow-Private-Network"); got != "true" {
		t.Errorf("Access-Control-Allow-Private-Network = %q, want true", got)
	}
}

func TestCompanion_ResourcesAdvertiseStableIdentity(t *testing.T) {
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "bridge-uuid", Version: "1.2.3"}, nil)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/resources", nil)
	req.Header.Set("X-Plex-Client-Identifier", "controller-uuid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if got := resp.Header.Get("X-Plex-Client-Identifier"); got != "bridge-uuid" {
		t.Errorf("X-Plex-Client-Identifier = %q, want bridge-uuid", got)
	}
	if got := resp.Header.Get("X-Plex-Provides"); got != "client,player,provider-playback" {
		t.Errorf("X-Plex-Provides = %q, want client,player,provider-playback", got)
	}
	if got := resp.Header.Get("X-Plex-Platform"); got != "Linux" {
		t.Errorf("X-Plex-Platform = %q, want Linux", got)
	}
	if got := resp.Header.Get("X-Plex-Protocol-Version"); got != "2" {
		t.Errorf("X-Plex-Protocol-Version = %q, want 2", got)
	}
	if got := resp.Header.Get("X-Plex-Protocol-Capabilities"); got != "timeline,playback,navigation,playqueues,provider-playback" {
		t.Errorf("X-Plex-Protocol-Capabilities = %q, want full Plex target capabilities", got)
	}

	body, _ := io.ReadAll(resp.Body)
	for _, want := range []string{
		`machineIdentifier="bridge-uuid"`,
		`protocol="plex"`,
		`protocolVersion="2"`,
		`protocolCapabilities="timeline,playback,navigation,playqueues,provider-playback"`,
		`product="GroovyRelay"`,
		`version="1.2.3"`,
		`platform="Linux"`,
		`device="MiSTer"`,
		`model="MiSTer"`,
		`provides="client,player,provider-playback"`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("resources missing %q: %s", want, body)
		}
	}
}

func TestCompanion_AdvertisedNavigationEndpointsReturnOK(t *testing.T) {
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "bridge-uuid", Version: "1.2.3"}, nil)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	for _, path := range []string{
		"/player/navigation/home",
		"/player/navigation/music",
		"/player/navigation/back",
		"/player/navigation/select",
	} {
		resp, err := http.Get(ts.URL + path + "?commandID=1&X-Plex-Target-Client-Identifier=bridge-uuid")
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s status = %d, want %d", path, resp.StatusCode, http.StatusOK)
		}
	}
}

// fakeCore is a SessionManager test double: records the last StartSession
// request, tracks pause/play/stop/seek calls, and can be queried for Status.
type fakeCore struct {
	mu       sync.Mutex
	lastReq  core.SessionRequest
	starts   int
	paused   bool
	played   bool
	stopped  bool
	lastSeek int
	status   core.SessionStatus
	nextGen  uint64
	startErr error
	vizMode  string

	// auto-advance test controls
	notIdle            bool // when true, StartSessionIfIdle reports not-started
	startIfIdleCalls   int
	stopIfRefCalls     int
	stopIfSessionCalls int
	stopIfSessionRef   string
	stopIfSessionGen   uint64
	onStartIfIdle      func()
	onAfterStartIfIdle func(core.SessionStatus)
	statusCalls        int
	onStatus           func(core.SessionStatus, int)
}

func (f *fakeCore) nextGenerationLocked() uint64 {
	f.nextGen++
	if f.nextGen == 0 {
		f.nextGen = 1
	}
	return f.nextGen
}

func (f *fakeCore) StartSession(r core.SessionRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastReq = r
	f.starts++
	f.status = core.SessionStatus{
		State:      core.StatePlaying,
		AdapterRef: r.AdapterRef,
		MediaKind:  core.NormalizeMediaKind(r.MediaKind),
		Generation: f.nextGenerationLocked(),
	}
	return f.startErr
}
func (f *fakeCore) StartSessionIfIdle(r core.SessionRequest) (bool, error) {
	_, started, err := f.startSessionIfIdle(r)
	return started, err
}
func (f *fakeCore) StartSessionIfIdleSnapshot(r core.SessionRequest) (core.SessionStatus, bool, error) {
	return f.startSessionIfIdle(r)
}
func (f *fakeCore) startSessionIfIdle(r core.SessionRequest) (core.SessionStatus, bool, error) {
	if f.onStartIfIdle != nil {
		f.onStartIfIdle()
	}
	f.mu.Lock()
	f.startIfIdleCalls++
	if f.notIdle {
		f.mu.Unlock()
		return core.SessionStatus{}, false, nil
	}
	f.lastReq = r
	if f.startErr != nil {
		f.mu.Unlock()
		return core.SessionStatus{}, true, f.startErr
	}
	f.starts++
	f.status = core.SessionStatus{
		State:      core.StatePlaying,
		AdapterRef: r.AdapterRef,
		MediaKind:  core.NormalizeMediaKind(r.MediaKind),
		Generation: f.nextGenerationLocked(),
	}
	startedStatus := f.status
	hook := f.onAfterStartIfIdle
	f.mu.Unlock()
	if hook != nil {
		hook(startedStatus)
	}
	return startedStatus, true, nil
}
func (f *fakeCore) Pause() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paused = true
	return nil
}
func (f *fakeCore) Play() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.played = true
	return nil
}
func (f *fakeCore) Stop() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = true
	f.status = core.SessionStatus{State: core.StateIdle}
	return nil
}
func (f *fakeCore) StopIfAdapterRef(ref string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopIfRefCalls++
	if f.status.AdapterRef != ref {
		return false, nil
	}
	f.stopped = true
	f.status = core.SessionStatus{State: core.StateIdle}
	return true, nil
}
func (f *fakeCore) StopIfSession(ref string, generation uint64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopIfSessionCalls++
	f.stopIfSessionRef = ref
	f.stopIfSessionGen = generation
	if ref == "" || generation == 0 || f.status.AdapterRef != ref || f.status.Generation != generation {
		return false, nil
	}
	f.stopped = true
	f.status = core.SessionStatus{State: core.StateIdle}
	return true, nil
}
func (f *fakeCore) SeekTo(ms int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastSeek = ms
	return nil
}
func (f *fakeCore) Status() core.SessionStatus {
	f.mu.Lock()
	f.statusCalls++
	call := f.statusCalls
	st := f.status
	hook := f.onStatus
	f.mu.Unlock()
	if hook != nil {
		hook(st, call)
	}
	return st
}
func (f *fakeCore) VisualizerMode() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.vizMode
}
func (f *fakeCore) DropActiveCast(reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = true
	return nil
}

func TestPlayMedia_ParsesFields(t *testing.T) {
	fc := &fakeCore{}
	c := NewCompanion(CompanionConfig{
		DeviceName:  "MiSTer",
		DeviceUUID:  "our-uuid",
		ProfileName: "Custom Profile",
	}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	url := ts.URL + "/player/playback/playMedia?" +
		"address=192.168.1.10&port=32400&protocol=http&" +
		"key=%2Flibrary%2Fmetadata%2F42&offset=0&" +
		"token=tok&type=video"
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("X-Plex-Client-Identifier", "client-1")
	req.Header.Set("X-Plex-Target-Client-Identifier", "our-uuid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("status = %d", resp.StatusCode)
	}
	// Adapter should have constructed a stream URL and called core.StartSession.
	if fc.lastReq.StreamURL == "" {
		t.Error("adapter did not construct a stream URL")
	}
	if fc.lastReq.AdapterRef != "/library/metadata/42" {
		t.Errorf("AdapterRef = %q, want /library/metadata/42", fc.lastReq.AdapterRef)
	}
	// The raw token is opaque to core but should be embedded in the stream URL.
	if !strings.Contains(fc.lastReq.StreamURL, "X-Plex-Token=tok") {
		t.Errorf("stream URL missing plex token: %s", fc.lastReq.StreamURL)
	}
	if !strings.Contains(fc.lastReq.StreamURL, "X-Plex-Client-Identifier=our-uuid") {
		t.Errorf("stream URL missing stable bridge client identifier: %s", fc.lastReq.StreamURL)
	}
	if strings.Contains(fc.lastReq.StreamURL, "X-Plex-Client-Identifier=client-1") {
		t.Errorf("stream URL should not use controller client identifier: %s", fc.lastReq.StreamURL)
	}
	if !strings.Contains(fc.lastReq.StreamURL, "X-Plex-Device-Name=MiSTer") {
		t.Errorf("stream URL missing bridge device name: %s", fc.lastReq.StreamURL)
	}
	if !strings.Contains(fc.lastReq.StreamURL, "X-Plex-Client-Profile-Name=Custom+Profile") {
		t.Errorf("stream URL missing plex profile name: %s", fc.lastReq.StreamURL)
	}
	if !strings.Contains(fc.lastReq.StreamURL, "transcodeSessionId=") {
		t.Errorf("stream URL missing transcode session id: %s", fc.lastReq.StreamURL)
	}
	if fc.lastReq.OnStop == nil {
		t.Error("plex session should register transcode cleanup callback")
	}
	if !fc.lastReq.Capabilities.CanPause || !fc.lastReq.Capabilities.CanSeek {
		t.Errorf("expected CanPause+CanSeek capabilities, got %+v", fc.lastReq.Capabilities)
	}
}

func TestPlayMediaRecordsCompanionHistory(t *testing.T) {
	fc := &fakeCore{}
	c := NewCompanion(CompanionConfig{
		DeviceName:  "MiSTer",
		DeviceUUID:  "our-uuid",
		ProfileName: "Custom Profile",
	}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	serverURL, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	host, port, err := net.SplitHostPort(serverURL.Host)
	if err != nil {
		t.Fatal(err)
	}
	q := url.Values{}
	q.Set("address", host)
	q.Set("port", port)
	q.Set("protocol", serverURL.Scheme)
	q.Set("key", "/library/metadata/42")
	q.Set("token", "tok")
	q.Set("type", "video")
	q.Set("title", "Big Buck Bunny")

	resp, err := http.Get(ts.URL + "/player/playback/playMedia?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	history := c.CompanionHistory()
	if len(history) != 1 {
		t.Fatalf("CompanionHistory len = %d, want 1", len(history))
	}
	entry := history[0]
	if entry.Title != "Big Buck Bunny" {
		t.Fatalf("history Title = %q, want Big Buck Bunny", entry.Title)
	}
	if entry.URLDisplay != "/library/metadata/42" {
		t.Fatalf("history URLDisplay = %q, want /library/metadata/42", entry.URLDisplay)
	}
	if entry.LastPlayed.IsZero() {
		t.Fatalf("history LastPlayed is zero")
	}
}

func TestCompanionHistorySurvivesNewCompanion(t *testing.T) {
	dataDir := t.TempDir()
	c := NewCompanion(CompanionConfig{DataDir: dataDir}, &fakeCore{})
	c.rememberCompanionHistory(
		PlayMediaRequest{MediaKey: "/library/metadata/42", Title: "Big Buck Bunny"},
		core.SessionRequest{AdapterRef: "plex:/library/metadata/42"},
	)

	fresh := NewCompanion(CompanionConfig{DataDir: dataDir}, &fakeCore{})
	history := fresh.CompanionHistory()
	if len(history) != 1 {
		t.Fatalf("fresh CompanionHistory len = %d, want 1", len(history))
	}
	if history[0].Title != "Big Buck Bunny" || history[0].URLDisplay != "/library/metadata/42" {
		t.Fatalf("fresh history[0] = %+v, want persisted Plex row", history[0])
	}
	if history[0].LastPlayed.IsZero() {
		t.Fatalf("fresh history LastPlayed is zero")
	}
}

// TestPlayMedia_VideoPopulatesDisplayMetadata proves the PRIMARY initial
// video-cast path (handlePlayMedia) fetches PMS metadata and composes the
// three VFD tiers show-first, not just seek/skip restarts. The mock PMS
// serves an episode <Video> for the metadata key.
func TestPlayMedia_VideoPopulatesDisplayMetadata(t *testing.T) {
	pms := newLoopbackServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<MediaContainer><Video type="episode" title="The Constant" grandparentTitle="Lost" index="5" parentIndex="4" year="2008"/></MediaContainer>`))
	}))
	defer pms.Close()
	u, err := url.Parse(pms.URL)
	if err != nil {
		t.Fatal(err)
	}

	fc := &fakeCore{}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid"}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	q := url.Values{}
	q.Set("address", u.Hostname())
	q.Set("port", u.Port())
	q.Set("protocol", "http")
	q.Set("key", "/library/metadata/42")
	q.Set("offset", "0")
	q.Set("token", "tok")
	q.Set("type", "episode")
	q.Set("title", "controller title")
	req, _ := http.NewRequest("GET", ts.URL+"/player/playback/playMedia?"+q.Encode(), nil)
	req.Header.Set("X-Plex-Target-Client-Identifier", "our-uuid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	d := fc.lastReq.DisplayMetadata
	if d.Primary != "Lost" || d.Secondary != "The Constant" || d.Tertiary != "S04E05 · 2008" {
		t.Fatalf("video initial-play display = %+v", d)
	}
}

func TestPlayMedia_ResolvesPlayQueueItemIDFromContainerKey(t *testing.T) {
	var gotPath string
	var gotQuery url.Values
	pms := newLoopbackServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Capture only play-queue fetches; the video metadata fetch
		// (videoDisplayForPlay) arrives afterward and would otherwise
		// overwrite gotPath/gotQuery.
		if strings.HasPrefix(r.URL.Path, "/playQueues/") {
			gotPath = r.URL.Path
			gotQuery = r.URL.Query()
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<MediaContainer size="3" playQueueID="99" playQueueVersion="2">
			<Video key="/library/metadata/41" ratingKey="41" playQueueItemID="1"/>
			<Video key="/library/metadata/42" ratingKey="42" playQueueItemID="2"/>
			<Video key="/library/metadata/43" ratingKey="43" playQueueItemID="3"/>
		</MediaContainer>`))
	}))
	defer pms.Close()
	u, err := url.Parse(pms.URL)
	if err != nil {
		t.Fatal(err)
	}

	fc := &fakeCore{}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid"}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	q := url.Values{}
	q.Set("address", u.Hostname())
	q.Set("port", u.Port())
	q.Set("protocol", "http")
	q.Set("key", "/library/metadata/42")
	q.Set("containerKey", "/playQueues/99?own=1")
	q.Set("offset", "0")
	q.Set("token", "tok")
	q.Set("type", "video")
	resp, err := http.Get(ts.URL + "/player/playback/playMedia?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}

	if gotPath != "/playQueues/99" {
		t.Errorf("play queue path = %q, want /playQueues/99", gotPath)
	}
	for key, want := range map[string]string{
		"own":           "1",
		"includeBefore": "1",
		"includeAfter":  "1",
		"X-Plex-Token":  "tok",
	} {
		if got := gotQuery.Get(key); got != want {
			t.Errorf("query %s = %q, want %q", key, got, want)
		}
	}
	if got := c.lastPlaySession().PlayQueueItemID; got != "2" {
		t.Errorf("remembered PlayQueueItemID = %q, want 2", got)
	}
	if got := c.lastPlaySession().PlayQueueID; got != "99" {
		t.Errorf("remembered PlayQueueID = %q, want 99", got)
	}
	if got := c.lastPlaySession().PlayQueueVersion; got != "2" {
		t.Errorf("remembered PlayQueueVersion = %q, want 2", got)
	}
}

func TestPlayMedia_UsesConfiguredModelinePreset(t *testing.T) {
	fc := &fakeCore{}
	c := NewCompanion(CompanionConfig{
		DeviceName:  "MiSTer",
		DeviceUUID:  "our-uuid",
		ProfileName: "Plex Home Theater",
		Modeline:    "PAL_576i",
	}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	url := ts.URL + "/player/playback/playMedia?" +
		"address=192.168.1.10&port=32400&protocol=http&" +
		"key=%2Flibrary%2Fmetadata%2F42&offset=0&token=tok&type=video"
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("X-Plex-Target-Client-Identifier", "our-uuid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(fc.lastReq.StreamURL, "videoResolution=720x576") {
		t.Errorf("stream URL should use PAL_576i target shape: %s", fc.lastReq.StreamURL)
	}
	if !strings.Contains(fc.lastReq.StreamURL, "resolution%3A720x576") {
		t.Errorf("stream URL should advertise PAL_576i capabilities: %s", fc.lastReq.StreamURL)
	}
}

func TestSeekTo_UsesLiveModelineMirror(t *testing.T) {
	fc := &fakeCore{status: core.SessionStatus{State: core.StatePlaying, Position: 1000 * time.Millisecond}}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid"}, fc)
	c.SetModeline("PAL_288p")
	c.rememberPlaySession(PlayMediaRequest{
		PlexServerAddress:  "192.168.1.10",
		PlexServerPort:     "32400",
		PlexServerScheme:   "http",
		MediaKey:           "/library/metadata/42",
		MediaType:          "video",
		PlexToken:          "tok",
		TranscodeSessionID: "old-transcode-id",
	})
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/player/playback/seekTo?offset=90000")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(fc.lastReq.StreamURL, "videoResolution=384x288") {
		t.Errorf("seek restart URL should use live PAL_288p target shape: %s", fc.lastReq.StreamURL)
	}
	if strings.Contains(fc.lastReq.StreamURL, "videoResolution=720x288") {
		t.Errorf("seek restart URL must not use non-4:3 progressive target: %s", fc.lastReq.StreamURL)
	}
}

func TestPlayMedia_HonorsConfiguredMaxBitrate(t *testing.T) {
	fc := &fakeCore{}
	c := NewCompanion(CompanionConfig{
		DeviceName:          "MiSTer",
		DeviceUUID:          "our-uuid",
		MaxVideoBitrateKbps: 6000,
	}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	url := ts.URL + "/player/playback/playMedia?" +
		"address=192.168.1.10&port=32400&protocol=http&" +
		"key=%2Flibrary%2Fmetadata%2F42&offset=0&token=tok&type=video"
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("X-Plex-Client-Identifier", "client-1")
	req.Header.Set("X-Plex-Target-Client-Identifier", "our-uuid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if !strings.Contains(fc.lastReq.StreamURL, "maxVideoBitrate=6000") {
		t.Errorf("stream URL did not honor configured max bitrate: %s", fc.lastReq.StreamURL)
	}
}

func TestCompanion_SetMaxVideoBitrateKbpsTakesEffectOnNextPlay(t *testing.T) {
	fc := &fakeCore{}
	c := NewCompanion(CompanionConfig{
		DeviceName:          "MiSTer",
		DeviceUUID:          "our-uuid",
		MaxVideoBitrateKbps: 1500,
	}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	c.SetMaxVideoBitrateKbps(8000)

	url := ts.URL + "/player/playback/playMedia?" +
		"address=192.168.1.10&port=32400&protocol=http&" +
		"key=%2Flibrary%2Fmetadata%2F42&offset=0&token=tok&type=video"
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("X-Plex-Client-Identifier", "client-1")
	req.Header.Set("X-Plex-Target-Client-Identifier", "our-uuid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if !strings.Contains(fc.lastReq.StreamURL, "maxVideoBitrate=8000") {
		t.Errorf("post-update bitrate not picked up: %s", fc.lastReq.StreamURL)
	}
	if strings.Contains(fc.lastReq.StreamURL, "maxVideoBitrate=1500") {
		t.Errorf("stale bitrate leaked through: %s", fc.lastReq.StreamURL)
	}
}

func TestPlayMedia_ApplicationRouteDelegatesToCore(t *testing.T) {
	fc := &fakeCore{}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer"}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	url := ts.URL + "/player/application/playMedia?" +
		"address=192.168.1.10&port=32400&protocol=http&" +
		"key=%2Flibrary%2Fmetadata%2F99&offset=0&token=tok&type=video"
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("X-Plex-Client-Identifier", "client-2")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("status = %d", resp.StatusCode)
	}
	if fc.lastReq.AdapterRef != "/library/metadata/99" {
		t.Errorf("AdapterRef = %q, want /library/metadata/99", fc.lastReq.AdapterRef)
	}
}

func TestPlexCompanion_PlayMediaMusicBuildsVisualizerSession(t *testing.T) {
	pms := newLoopbackServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/metadata/42":
			_, _ = w.Write([]byte(`<MediaContainer size="1">
				<Track title="Blue Monday" grandparentTitle="New Order"
					parentTitle="Power Corruption &amp; Lies" duration="449000">
					<Media><Part id="99" key="/library/parts/99/file.mp3"/></Media>
				</Track>
			</MediaContainer>`))
		default:
			t.Errorf("unexpected PMS path %q", r.URL.Path)
			http.Error(w, "unexpected PMS path", http.StatusNotFound)
			return
		}
	}))
	defer pms.Close()
	pmsURL, _ := url.Parse(pms.URL)

	fc := &fakeCore{}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid", Version: "dev"}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	reqURL := ts.URL + "/player/playback/playMedia?" +
		"protocol=http&address=" + pmsURL.Hostname() + "&port=" + pmsURL.Port() + "&" +
		"key=%2Flibrary%2Fmetadata%2F42&offset=12000&token=tok&type=track&title=Controller+Title"
	req, _ := http.NewRequest(http.MethodGet, reqURL, nil)
	req.Header.Set("X-Plex-Target-Client-Identifier", "our-uuid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}

	got := fc.lastReq
	if got.MediaKind != core.MediaKindMusic {
		t.Fatalf("MediaKind = %q, want music", got.MediaKind)
	}
	// Plex stays neutral about the user's visualizer choice. It supplies the
	// legacy compatibility mode here; core.Manager resolves the configured
	// bridge visualizer mode when the session starts.
	if !got.Visualizer.Enabled || got.Visualizer.Mode != core.VisualizerModeRetroAnalyzer {
		t.Fatalf("Visualizer = %+v, want enabled compatibility retro analyzer", got.Visualizer)
	}
	if got.Title != "Controller Title" {
		t.Fatalf("Title = %q, want controller title", got.Title)
	}
	if got.Visualizer.Metadata.Title != "Controller Title" {
		t.Fatalf("visualizer title = %q, want controller title", got.Visualizer.Metadata.Title)
	}
	if got.Visualizer.Metadata.Artist != "New Order" || got.Visualizer.Metadata.Album != "Power Corruption & Lies" {
		t.Fatalf("metadata = %+v", got.Visualizer.Metadata)
	}
	if got.Visualizer.Metadata.Duration != 449*time.Second {
		t.Fatalf("Duration = %v, want 449s", got.Visualizer.Metadata.Duration)
	}
	if !strings.HasPrefix(got.StreamURL, pms.URL+"/library/parts/99/file.mp3") {
		t.Fatalf("StreamURL = %s, want direct Plex part URL", got.StreamURL)
	}
	if !strings.Contains(got.StreamURL, "X-Plex-Token=tok") {
		t.Fatalf("StreamURL missing Plex token: %s", got.StreamURL)
	}
	if strings.Contains(got.StreamURL, "/music/:/transcode/") || strings.Contains(got.StreamURL, "/video/:/") {
		t.Fatalf("music stream URL should not use PMS transcode endpoint: %s", got.StreamURL)
	}
	if !got.DirectPlay {
		t.Fatalf("DirectPlay = false, want true so core seeks direct audio with ffmpeg")
	}
	if got.AdapterRef == "/library/metadata/42" || !strings.Contains(got.AdapterRef, ":") {
		t.Fatalf("AdapterRef should include transcode identity for music cleanup, got %q", got.AdapterRef)
	}
}

func TestPlexCompanion_MusicDirectPlayRejectsForeignPartKey(t *testing.T) {
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid", Version: "dev"}, nil)
	req := c.musicSessionRequestForPlay(PlayMediaRequest{
		PlexServerScheme:   "http",
		PlexServerAddress:  "127.0.0.1",
		PlexServerPort:     "32400",
		MediaKey:           "/library/metadata/42",
		PlexToken:          "tok",
		SessionID:          "session-1",
		TranscodeSessionID: "tsid-1",
	}, MusicMetadata{
		Title:   "Blue Monday",
		PartKey: "https://evil.example/file.mp3",
	})
	if req.DirectPlay {
		t.Fatal("DirectPlay = true for foreign absolute PartKey, want transcode fallback")
	}
	if strings.Contains(req.StreamURL, "evil.example") {
		t.Fatalf("StreamURL used foreign PartKey: %s", req.StreamURL)
	}
	if !strings.Contains(req.StreamURL, "/music/:/transcode/universal/start.mp3") {
		t.Fatalf("StreamURL = %s, want music transcode fallback", req.StreamURL)
	}
}

func TestPlexCompanion_PlayMediaMusicCachesArtworkAndCleansUp(t *testing.T) {
	var artToken string
	pms := newLoopbackServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/metadata/42":
			_, _ = w.Write([]byte(`<MediaContainer size="1">
				<Track title="Blue Monday" grandparentTitle="New Order"
					parentTitle="Power Corruption &amp; Lies" duration="449000"
					thumb="/art/track.png" parentThumb="/art/album.png" grandparentThumb="/art/artist.png">
					<Media><Part id="99" key="/library/parts/99/file.mp3"/></Media>
				</Track>
			</MediaContainer>`))
		case "/art/track.png":
			artToken = r.URL.Query().Get("X-Plex-Token")
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(tinyPNGBody(t))
		default:
			t.Errorf("unexpected PMS path %q", r.URL.Path)
			http.Error(w, "unexpected PMS path", http.StatusNotFound)
		}
	}))
	defer pms.Close()
	pmsURL, _ := url.Parse(pms.URL)

	fc := &fakeCore{vizMode: string(core.VisualizerModeCoverVU)}
	dataDir := t.TempDir()
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid", Version: "dev", DataDir: dataDir}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	reqURL := ts.URL + "/player/playback/playMedia?" +
		"protocol=http&address=" + pmsURL.Hostname() + "&port=" + pmsURL.Port() + "&" +
		"key=%2Flibrary%2Fmetadata%2F42&offset=0&token=tok&type=track"
	req, _ := http.NewRequest(http.MethodGet, reqURL, nil)
	req.Header.Set("X-Plex-Target-Client-Identifier", "our-uuid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if artToken != "tok" {
		t.Fatalf("artwork token = %q, want tok", artToken)
	}
	path := fc.lastReq.Visualizer.Metadata.ArtworkPath
	if path == "" {
		t.Fatal("ArtworkPath empty")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("cached artwork stat: %v", err)
	}
	if fc.lastReq.OnStop == nil {
		t.Fatal("OnStop nil")
	}
	fc.lastReq.OnStop("stopped")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("cached artwork after OnStop stat err = %v, want missing", err)
	}
}

func TestPlexCompanion_PlayMediaMusicStartSessionFailureRemovesArtwork(t *testing.T) {
	pms := newLoopbackServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/metadata/42":
			_, _ = w.Write([]byte(`<MediaContainer size="1">
				<Track title="Blue Monday" grandparentTitle="New Order"
					parentTitle="Power Corruption &amp; Lies" thumb="/art/track.png">
					<Media><Part id="99" key="/library/parts/99/file.mp3"/></Media>
				</Track>
			</MediaContainer>`))
		case "/art/track.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(tinyPNGBody(t))
		default:
			t.Errorf("unexpected PMS path %q", r.URL.Path)
			http.Error(w, "unexpected PMS path", http.StatusNotFound)
		}
	}))
	defer pms.Close()
	pmsURL, _ := url.Parse(pms.URL)

	fc := &fakeCore{startErr: errors.New("reject"), vizMode: string(core.VisualizerModeCoverVU)}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid", Version: "dev", DataDir: t.TempDir()}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	reqURL := ts.URL + "/player/playback/playMedia?" +
		"protocol=http&address=" + pmsURL.Hostname() + "&port=" + pmsURL.Port() + "&" +
		"key=%2Flibrary%2Fmetadata%2F42&offset=0&token=tok&type=track"
	req, _ := http.NewRequest(http.MethodGet, reqURL, nil)
	req.Header.Set("X-Plex-Target-Client-Identifier", "our-uuid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s, want 400", resp.StatusCode, body)
	}

	path := fc.lastReq.Visualizer.Metadata.ArtworkPath
	if path == "" {
		t.Fatal("ArtworkPath empty")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("cached artwork after StartSession failure stat err = %v, want missing", err)
	}
}

func TestPlexCompanion_PlayMediaMusicRejectsForeignArtworkURL(t *testing.T) {
	pms := newLoopbackServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/library/metadata/42" {
			t.Errorf("unexpected PMS path %q", r.URL.Path)
			http.Error(w, "unexpected PMS path", http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`<MediaContainer size="1">
			<Track title="Blue Monday" grandparentTitle="New Order"
				parentTitle="Power Corruption &amp; Lies" duration="449000"
				thumb="https://example.invalid/cover.png">
				<Media><Part id="99" key="/library/parts/99/file.mp3"/></Media>
			</Track>
		</MediaContainer>`))
	}))
	defer pms.Close()
	pmsURL, _ := url.Parse(pms.URL)

	fc := &fakeCore{vizMode: string(core.VisualizerModeCoverVU)}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid", Version: "dev", DataDir: t.TempDir()}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	reqURL := ts.URL + "/player/playback/playMedia?" +
		"protocol=http&address=" + pmsURL.Hostname() + "&port=" + pmsURL.Port() + "&" +
		"key=%2Flibrary%2Fmetadata%2F42&offset=0&token=tok&type=track"
	req, _ := http.NewRequest(http.MethodGet, reqURL, nil)
	req.Header.Set("X-Plex-Target-Client-Identifier", "our-uuid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if fc.starts != 1 {
		t.Fatalf("StartSession calls = %d, want 1", fc.starts)
	}
	if fc.lastReq.Visualizer.Metadata.ArtworkPath != "" {
		t.Fatalf("ArtworkPath = %q, want empty", fc.lastReq.Visualizer.Metadata.ArtworkPath)
	}
}

func TestPlexCompanion_PlayMediaMusicSkipsArtworkFetchForNonCoverMode(t *testing.T) {
	pms := newLoopbackServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/metadata/42":
			_, _ = w.Write([]byte(`<MediaContainer size="1">
				<Track title="Blue Monday" grandparentTitle="New Order"
					parentTitle="Power Corruption &amp; Lies" thumb="/art/track.png">
					<Media><Part id="99" key="/library/parts/99/file.mp3"/></Media>
				</Track>
			</MediaContainer>`))
		case "/art/track.png":
			t.Error("artwork endpoint should not be fetched for non-cover visualizer mode")
			http.Error(w, "unexpected artwork fetch", http.StatusInternalServerError)
		default:
			t.Errorf("unexpected PMS path %q", r.URL.Path)
			http.Error(w, "unexpected PMS path", http.StatusNotFound)
		}
	}))
	defer pms.Close()
	pmsURL, _ := url.Parse(pms.URL)

	fc := &fakeCore{vizMode: string(core.VisualizerModeRetroAnalyzer)}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid", Version: "dev", DataDir: t.TempDir()}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	reqURL := ts.URL + "/player/playback/playMedia?" +
		"protocol=http&address=" + pmsURL.Hostname() + "&port=" + pmsURL.Port() + "&" +
		"key=%2Flibrary%2Fmetadata%2F42&offset=0&token=tok&type=track"
	req, _ := http.NewRequest(http.MethodGet, reqURL, nil)
	req.Header.Set("X-Plex-Target-Client-Identifier", "our-uuid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if fc.lastReq.Visualizer.Metadata.ArtworkPath != "" {
		t.Fatalf("ArtworkPath = %q, want empty for non-cover mode", fc.lastReq.Visualizer.Metadata.ArtworkPath)
	}
}

func TestPlexCompanion_PlayMediaVideoTypeSkipsMusicMetadata(t *testing.T) {
	fc := &fakeCore{}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid"}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/player/playback/playMedia?"+
		"address=192.168.1.10&port=32400&protocol=http&"+
		"key=%2Flibrary%2Fmetadata%2F42&offset=0&token=tok&type=video", nil)
	req.Header.Set("X-Plex-Target-Client-Identifier", "our-uuid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if fc.lastReq.MediaKind == core.MediaKindMusic || fc.lastReq.Visualizer.Enabled {
		t.Fatalf("video playMedia incorrectly used visualizer: %+v", fc.lastReq)
	}
}

func TestPlexCompanion_PlayMediaMissingTypeUsesTrackMetadata(t *testing.T) {
	pms := newLoopbackServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/library/metadata/42" {
			t.Errorf("unexpected PMS path %q", r.URL.Path)
			http.Error(w, "unexpected PMS path", http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`<MediaContainer size="1">
			<Track title="Blue Monday" grandparentTitle="New Order"
				parentTitle="Power Corruption &amp; Lies" duration="449000"/>
		</MediaContainer>`))
	}))
	defer pms.Close()
	pmsURL, _ := url.Parse(pms.URL)

	fc := &fakeCore{}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid", Version: "dev"}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	reqURL := ts.URL + "/player/playback/playMedia?" +
		"protocol=http&address=" + pmsURL.Hostname() + "&port=" + pmsURL.Port() + "&" +
		"key=%2Flibrary%2Fmetadata%2F42&offset=0&token=tok"
	req, _ := http.NewRequest(http.MethodGet, reqURL, nil)
	req.Header.Set("X-Plex-Target-Client-Identifier", "our-uuid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if fc.lastReq.MediaKind != core.MediaKindMusic || !fc.lastReq.Visualizer.Enabled {
		t.Fatalf("missing-type track metadata did not use visualizer: %+v", fc.lastReq)
	}
	if fc.lastReq.Title != "Blue Monday" {
		t.Fatalf("Title = %q, want PMS metadata title", fc.lastReq.Title)
	}
	if fc.lastReq.Visualizer.Metadata.Title != "Blue Monday" {
		t.Fatalf("visualizer title = %q, want PMS metadata title", fc.lastReq.Visualizer.Metadata.Title)
	}
}

// TestPlexCompanion_PlayMediaMusicEmptyMetadataFallsBackToNowPlaying covers
// the case where PMS returns no Track metadata. Plex library URIs end in a
// numeric ratingKey, so the prior basename fallback rendered "42" on the
// CRT — worse than the generic "Now Playing" string, which is now used.
func TestPlexCompanion_PlayMediaMusicEmptyMetadataFallsBackToNowPlaying(t *testing.T) {
	pms := newLoopbackServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/library/metadata/42" {
			t.Errorf("unexpected PMS path %q", r.URL.Path)
			http.Error(w, "unexpected PMS path", http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`<MediaContainer size="0"></MediaContainer>`))
	}))
	defer pms.Close()
	pmsURL, _ := url.Parse(pms.URL)

	fc := &fakeCore{}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid", Version: "dev"}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	reqURL := ts.URL + "/player/playback/playMedia?" +
		"protocol=http&address=" + pmsURL.Hostname() + "&port=" + pmsURL.Port() + "&" +
		"key=%2Flibrary%2Fmetadata%2F42&offset=0&token=tok&type=track"
	req, _ := http.NewRequest(http.MethodGet, reqURL, nil)
	req.Header.Set("X-Plex-Target-Client-Identifier", "our-uuid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if fc.lastReq.Title != "Now Playing" {
		t.Fatalf("Title = %q, want %q", fc.lastReq.Title, "Now Playing")
	}
	if fc.lastReq.Visualizer.Metadata.Title != "Now Playing" {
		t.Fatalf("visualizer title = %q, want %q", fc.lastReq.Visualizer.Metadata.Title, "Now Playing")
	}
}

func TestPlaybackCompatibilityRoutes_Return200(t *testing.T) {
	c := NewCompanion(CompanionConfig{}, &fakeCore{})
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	routes := []string{}
	for _, route := range routes {
		t.Run(route, func(t *testing.T) {
			resp, err := http.Get(ts.URL + route)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Errorf("status = %d", resp.StatusCode)
			}
		})
	}
}

func TestPlaybackQueueRoutesRequireActivePlexSession(t *testing.T) {
	c := NewCompanion(CompanionConfig{}, &fakeCore{})
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	for _, route := range []string{
		"/player/playback/refreshPlayQueue",
		"/player/playback/skipTo",
		"/player/playback/skipNext",
		"/player/playback/skipPrevious",
	} {
		t.Run(route, func(t *testing.T) {
			resp, err := http.Get(ts.URL + route)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", resp.StatusCode)
			}
		})
	}
}

func TestPause_DelegatesToCore(t *testing.T) {
	fc := &fakeCore{}
	c := NewCompanion(CompanionConfig{}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/player/playback/pause")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("status = %d", resp.StatusCode)
	}
	if !fc.paused {
		t.Error("core.Pause was not called")
	}
}

func TestPause_TargetedAtAnotherClientIsRejected(t *testing.T) {
	fc := &fakeCore{}
	c := NewCompanion(CompanionConfig{DeviceUUID: "bridge-uuid"}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/player/playback/pause?X-Plex-Target-Client-Identifier=ps4-uuid")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPreconditionFailed {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusPreconditionFailed)
	}
	if fc.paused {
		t.Error("core.Pause should not run for another target client identifier")
	}
}

func TestSeekTo_RestartsPlexTranscodeAtOffset(t *testing.T) {
	fc := &fakeCore{}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid"}, fc)
	c.rememberPlaySession(PlayMediaRequest{
		PlexServerAddress:  "192.168.1.10",
		PlexServerPort:     "32400",
		PlexServerScheme:   "http",
		MediaKey:           "/library/metadata/42",
		ContainerKey:       "/playQueues/99",
		MediaType:          "video",
		ClientID:           "controller-uuid",
		PlexToken:          "tok",
		TranscodeSessionID: "old-transcode-id",
	})
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/player/playback/seekTo?offset=90000&commandID=12")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("status = %d", resp.StatusCode)
	}
	if fc.lastSeek != 0 {
		t.Errorf("core.SeekTo should not be used for Plex transcodes, lastSeek = %d", fc.lastSeek)
	}
	if fc.starts != 1 {
		t.Errorf("StartSession calls = %d, want 1", fc.starts)
	}
	if fc.lastReq.SeekOffsetMs != 90000 {
		t.Errorf("SeekOffsetMs = %d, want 90000", fc.lastReq.SeekOffsetMs)
	}
	for _, want := range []string{
		"offset=90",
		"transcodeSessionId=",
		"X-Plex-Client-Identifier=our-uuid",
		"X-Plex-Token=tok",
	} {
		if !strings.Contains(fc.lastReq.StreamURL, want) {
			t.Errorf("seek restart URL missing %q: %s", want, fc.lastReq.StreamURL)
		}
	}
	if strings.Contains(fc.lastReq.StreamURL, "old-transcode-id") {
		t.Errorf("seek restart should use a fresh transcode session id: %s", fc.lastReq.StreamURL)
	}
	got := c.lastPlaySession()
	if got.OffsetMs != 90000 {
		t.Errorf("remembered OffsetMs = %d, want 90000", got.OffsetMs)
	}
	if got.CommandID != "12" {
		t.Errorf("remembered CommandID = %q, want 12", got.CommandID)
	}
}

func TestSeekTo_RestoresPausedStateAfterRestart(t *testing.T) {
	fc := &fakeCore{status: core.SessionStatus{State: core.StatePaused, Position: 45000 * time.Millisecond}}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid"}, fc)
	c.rememberPlaySession(PlayMediaRequest{
		PlexServerAddress:  "192.168.1.10",
		PlexServerPort:     "32400",
		PlexServerScheme:   "http",
		MediaKey:           "/library/metadata/42",
		MediaType:          "video",
		ClientID:           "controller-uuid",
		PlexToken:          "tok",
		TranscodeSessionID: "old-transcode-id",
	})
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/player/playback/seekTo?offset=90000")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("status = %d", resp.StatusCode)
	}
	if fc.starts != 1 {
		t.Errorf("StartSession calls = %d, want 1", fc.starts)
	}
	if !fc.paused {
		t.Error("core.Pause should be called after paused seek restart")
	}
}

func TestSetStreams_SelectsStreamsAndRestartsAtCurrentPosition(t *testing.T) {
	var gotMethod string
	var gotPath string
	var gotQuery url.Values
	pms := newLoopbackServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/metadata/42":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<MediaContainer><Video><Media><Part id="99"/></Media></Video></MediaContainer>`))
		case "/library/parts/99":
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotQuery = r.URL.Query()
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer pms.Close()
	u, err := url.Parse(pms.URL)
	if err != nil {
		t.Fatal(err)
	}

	fc := &fakeCore{
		status: core.SessionStatus{
			State:    core.StatePlaying,
			Position: 83000 * time.Millisecond,
			Duration: 120000 * time.Millisecond,
		},
	}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid"}, fc)
	c.rememberPlaySession(PlayMediaRequest{
		PlexServerAddress:  u.Hostname(),
		PlexServerPort:     u.Port(),
		PlexServerScheme:   "http",
		MediaKey:           "/library/metadata/42",
		MediaType:          "video",
		ClientID:           "controller-uuid",
		PlexToken:          "tok",
		AudioStreamID:      "100",
		SubtitleStreamID:   "200",
		TranscodeSessionID: "old-transcode-id",
	})
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/player/playback/setStreams?audioStreamID=101&subtitleStreamID=0&commandID=14")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if gotMethod != http.MethodPut {
		t.Errorf("method = %q, want PUT", gotMethod)
	}
	if gotPath != "/library/parts/99" {
		t.Errorf("path = %q, want /library/parts/99", gotPath)
	}
	for key, want := range map[string]string{
		"audioStreamID":    "101",
		"subtitleStreamID": "0",
		"allParts":         "1",
		"X-Plex-Token":     "tok",
	} {
		if got := gotQuery.Get(key); got != want {
			t.Errorf("query %s = %q, want %q", key, got, want)
		}
	}
	if fc.starts != 1 {
		t.Errorf("StartSession calls = %d, want 1", fc.starts)
	}
	for _, want := range []string{
		"offset=83",
		"audioStreamID=101",
		"subtitleStreamID=0",
		"subtitles=none",
		"transcodeSessionId=",
	} {
		if !strings.Contains(fc.lastReq.StreamURL, want) {
			t.Errorf("setStreams restart URL missing %q: %s", want, fc.lastReq.StreamURL)
		}
	}
	got := c.lastPlaySession()
	if got.AudioStreamID != "101" {
		t.Errorf("remembered AudioStreamID = %q, want 101", got.AudioStreamID)
	}
	if got.SubtitleStreamID != "0" {
		t.Errorf("remembered SubtitleStreamID = %q, want 0", got.SubtitleStreamID)
	}
	if got.OffsetMs != 83000 {
		t.Errorf("remembered OffsetMs = %d, want 83000", got.OffsetMs)
	}
	if got.CommandID != "14" {
		t.Errorf("remembered CommandID = %q, want 14", got.CommandID)
	}
}

// TestSetStreams_MusicSessionIsNoOp pins the contract that a setStreams hit
// against a music cast never tears down the visualizer pipeline. Music has
// no subtitle stream and no per-track audio-stream selection within a single
// audio file; rebuilding for a `subtitleStreamID=0` nudge (the Plex Web
// "no subtitles" default) or for the gear panel re-issuing the current
// audio id would restart the song from the current position for no reason.
func TestSetStreams_MusicSessionIsNoOp(t *testing.T) {
	pms := newLoopbackServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("music setStreams must not contact PMS: %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected PMS call", http.StatusInternalServerError)
	}))
	defer pms.Close()
	u, err := url.Parse(pms.URL)
	if err != nil {
		t.Fatal(err)
	}

	fc := &fakeCore{
		status: core.SessionStatus{
			State:     core.StatePlaying,
			MediaKind: core.MediaKindMusic,
			Position:  83000 * time.Millisecond,
			Duration:  449000 * time.Millisecond,
		},
	}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid"}, fc)
	c.rememberPlaySession(PlayMediaRequest{
		PlexServerAddress:  u.Hostname(),
		PlexServerPort:     u.Port(),
		PlexServerScheme:   "http",
		MediaKey:           "/library/metadata/42",
		MediaType:          "track",
		ClientID:           "controller-uuid",
		PlexToken:          "tok",
		AudioStreamID:      "100",
		TranscodeSessionID: "live-music-transcode",
		Title:              "Controller Title",
	})
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	// The "no subtitles" nudge — different from current state, but
	// inapplicable to a music session. Must not trigger a rebuild.
	resp, err := http.Get(ts.URL + "/player/playback/setStreams?audioStreamID=101&subtitleStreamID=0&commandID=21")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if fc.starts != 0 {
		t.Fatalf("StartSession calls = %d, want 0 (music setStreams is a no-op)", fc.starts)
	}
	remembered := c.lastPlaySession()
	if remembered.TranscodeSessionID != "live-music-transcode" {
		t.Errorf("transcode session ID changed: %q (no-op should preserve it)", remembered.TranscodeSessionID)
	}
	if remembered.AudioStreamID != "100" {
		t.Errorf("remembered AudioStreamID = %q, want 100 unchanged", remembered.AudioStreamID)
	}
}

// Plex Web's in-player gear panel re-issues setStreams with the current
// audio + subtitle IDs whenever it opens. Treating that as a real change
// rebuilt the ffmpeg pipeline and made PMS surface "There was an unexpected
// error during playback" to the controller — see companion.go's no-op guard.
func TestSetStreams_NoOpWhenStreamsUnchanged(t *testing.T) {
	pms := newLoopbackServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected PMS call: %s %s", r.Method, r.URL.Path)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer pms.Close()
	u, err := url.Parse(pms.URL)
	if err != nil {
		t.Fatal(err)
	}

	fc := &fakeCore{status: core.SessionStatus{State: core.StatePlaying, Position: 83000 * time.Millisecond}}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid"}, fc)
	c.rememberPlaySession(PlayMediaRequest{
		PlexServerAddress:  u.Hostname(),
		PlexServerPort:     u.Port(),
		PlexServerScheme:   "http",
		MediaKey:           "/library/metadata/42",
		MediaType:          "video",
		ClientID:           "controller-uuid",
		PlexToken:          "tok",
		AudioStreamID:      "100",
		SubtitleStreamID:   "200",
		TranscodeSessionID: "live-transcode-id",
	})
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/player/playback/setStreams?audioStreamID=100&subtitleStreamID=200")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if fc.starts != 0 {
		t.Errorf("StartSession calls = %d, want 0 (no-op echo of current selection)", fc.starts)
	}
	got := c.lastPlaySession()
	if got.TranscodeSessionID != "live-transcode-id" {
		t.Errorf("transcode session ID changed: %q (no-op echo should preserve it)", got.TranscodeSessionID)
	}
}

func TestSetStreams_RestoresPausedStateAfterRestart(t *testing.T) {
	pms := newLoopbackServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/library/metadata/42":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<MediaContainer><Video><Media><Part id="99"/></Media></Video></MediaContainer>`))
		case "/library/parts/99":
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer pms.Close()
	u, err := url.Parse(pms.URL)
	if err != nil {
		t.Fatal(err)
	}

	fc := &fakeCore{status: core.SessionStatus{State: core.StatePaused, Position: 83000 * time.Millisecond}}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid"}, fc)
	c.rememberPlaySession(PlayMediaRequest{
		PlexServerAddress:  u.Hostname(),
		PlexServerPort:     u.Port(),
		PlexServerScheme:   "http",
		MediaKey:           "/library/metadata/42",
		MediaType:          "video",
		ClientID:           "controller-uuid",
		PlexToken:          "tok",
		TranscodeSessionID: "old-transcode-id",
	})
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/player/playback/setStreams?subtitleStreamID=0")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if fc.starts != 1 {
		t.Errorf("StartSession calls = %d, want 1", fc.starts)
	}
	if !fc.paused {
		t.Error("core.Pause should be called after paused setStreams restart")
	}
}

func TestDebugSession_ReportsLocalAndPMSChecks(t *testing.T) {
	pms := newLoopbackServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("X-Plex-Token") != "tok" {
			t.Errorf("missing PMS token on %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/xml")
		switch r.URL.Path {
		case "/status/sessions":
			_, _ = w.Write([]byte(`<MediaContainer size="1">
				<Video key="/library/metadata/42" ratingKey="42">
					<Player machineIdentifier="our-uuid"/>
				</Video>
			</MediaContainer>`))
		case "/transcode/sessions":
			_, _ = w.Write([]byte(`<MediaContainer size="1">
				<TranscodeSession key="/transcode/sessions/transcode-1" transcodeSessionId="transcode-1"/>
			</MediaContainer>`))
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer pms.Close()
	u, err := url.Parse(pms.URL)
	if err != nil {
		t.Fatal(err)
	}

	fc := &fakeCore{
		status: core.SessionStatus{
			State:    core.StatePlaying,
			Position: 12000 * time.Millisecond,
			Duration: 90000 * time.Millisecond,
		},
	}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid"}, fc)
	c.rememberPlaySession(PlayMediaRequest{
		PlexServerAddress:  u.Hostname(),
		PlexServerPort:     u.Port(),
		PlexServerScheme:   "http",
		MediaKey:           "/library/metadata/42",
		ContainerKey:       "/playQueues/99?own=1",
		PlexToken:          "tok",
		PlayQueueItemID:    "item-42",
		TranscodeSessionID: "transcode-1",
	})
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/debug/plex/session")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "tok") {
		t.Fatalf("debug response leaked Plex token: %s", body)
	}
	var got debugSessionReport
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.Local.State != core.StatePlaying {
		t.Errorf("state = %q, want playing", got.Local.State)
	}
	if got.Local.PositionMs != 12000 {
		t.Errorf("positionMs = %d, want 12000", got.Local.PositionMs)
	}
	if !got.Local.HasToken {
		t.Error("HasToken = false, want true")
	}
	if got.Local.MediaKey != "/library/metadata/42" {
		t.Errorf("MediaKey = %q, want /library/metadata/42", got.Local.MediaKey)
	}
	if !got.PMS.StatusSessions.OK || !got.PMS.StatusSessions.Matched || got.PMS.StatusSessions.Count != 1 {
		t.Errorf("status session check = %+v, want OK matched count=1", got.PMS.StatusSessions)
	}
	if !got.PMS.TranscodeSessions.OK || !got.PMS.TranscodeSessions.Matched || got.PMS.TranscodeSessions.Count != 1 {
		t.Errorf("transcode session check = %+v, want OK matched count=1", got.PMS.TranscodeSessions)
	}
	if strings.Contains(got.PMS.StatusSessions.URL, "X-Plex-Token") {
		t.Errorf("status sessions debug URL leaked token: %s", got.PMS.StatusSessions.URL)
	}
}

func TestSkipNext_FetchesPlayQueueAndRestartsNextItem(t *testing.T) {
	var gotPath string
	var gotQuery url.Values
	pms := newLoopbackServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Capture only play-queue fetches; video metadata fetches arrive
		// after the queue fetch and would overwrite gotPath/gotQuery.
		if strings.HasPrefix(r.URL.Path, "/playQueues/") {
			gotPath = r.URL.Path
			gotQuery = r.URL.Query()
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<MediaContainer size="3">
			<Video key="/library/metadata/41" ratingKey="41" playQueueItemID="1"/>
			<Video key="/library/metadata/42" ratingKey="42" playQueueItemID="2"/>
			<Video key="/library/metadata/43" ratingKey="43" playQueueItemID="3"/>
		</MediaContainer>`))
	}))
	defer pms.Close()
	u, err := url.Parse(pms.URL)
	if err != nil {
		t.Fatal(err)
	}

	fc := &fakeCore{}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid"}, fc)
	c.rememberPlaySession(PlayMediaRequest{
		PlexServerAddress:  u.Hostname(),
		PlexServerPort:     u.Port(),
		PlexServerScheme:   "http",
		MediaKey:           "/library/metadata/42",
		ContainerKey:       "/playQueues/99?own=1",
		MediaType:          "video",
		ClientID:           "controller-uuid",
		PlexToken:          "tok",
		PlayQueueItemID:    "2",
		TranscodeSessionID: "old-transcode-id",
	})
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/player/playback/skipNext?commandID=13")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if gotPath != "/playQueues/99" {
		t.Errorf("play queue path = %q, want /playQueues/99", gotPath)
	}
	for key, want := range map[string]string{
		"own":           "1",
		"includeBefore": "1",
		"includeAfter":  "1",
		"X-Plex-Token":  "tok",
	} {
		if got := gotQuery.Get(key); got != want {
			t.Errorf("query %s = %q, want %q", key, got, want)
		}
	}
	if fc.starts != 1 {
		t.Errorf("StartSession calls = %d, want 1", fc.starts)
	}
	if !strings.Contains(fc.lastReq.StreamURL, "path=%2Flibrary%2Fmetadata%2F43") {
		t.Errorf("skipNext URL should target next item: %s", fc.lastReq.StreamURL)
	}
	if !strings.Contains(fc.lastReq.StreamURL, "offset=0") {
		t.Errorf("skipNext URL should start next item at offset 0: %s", fc.lastReq.StreamURL)
	}
	got := c.lastPlaySession()
	if got.MediaKey != "/library/metadata/43" {
		t.Errorf("remembered MediaKey = %q, want /library/metadata/43", got.MediaKey)
	}
	if got.PlayQueueItemID != "3" {
		t.Errorf("remembered PlayQueueItemID = %q, want 3", got.PlayQueueItemID)
	}
	if got.CommandID != "13" {
		t.Errorf("remembered CommandID = %q, want 13", got.CommandID)
	}
}

func TestSkipTo_FetchesPlayQueueAndRestartsRequestedItem(t *testing.T) {
	pms := newLoopbackServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<MediaContainer size="3">
			<Video key="/library/metadata/41" ratingKey="41" playQueueItemID="1"/>
			<Video key="/library/metadata/42" ratingKey="42" playQueueItemID="2"/>
			<Video key="/library/metadata/43" ratingKey="43" playQueueItemID="3"/>
		</MediaContainer>`))
	}))
	defer pms.Close()
	u, err := url.Parse(pms.URL)
	if err != nil {
		t.Fatal(err)
	}

	fc := &fakeCore{}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid"}, fc)
	c.rememberPlaySession(PlayMediaRequest{
		PlexServerAddress:  u.Hostname(),
		PlexServerPort:     u.Port(),
		PlexServerScheme:   "http",
		MediaKey:           "/library/metadata/41",
		ContainerKey:       "/playQueues/99",
		MediaType:          "video",
		ClientID:           "controller-uuid",
		PlexToken:          "tok",
		PlayQueueItemID:    "1",
		TranscodeSessionID: "old-transcode-id",
	})
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/player/playback/skipTo?playQueueItemID=3&commandID=15")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if fc.starts != 1 {
		t.Errorf("StartSession calls = %d, want 1", fc.starts)
	}
	if !strings.Contains(fc.lastReq.StreamURL, "path=%2Flibrary%2Fmetadata%2F43") {
		t.Errorf("skipTo URL should target requested item: %s", fc.lastReq.StreamURL)
	}
	got := c.lastPlaySession()
	if got.MediaKey != "/library/metadata/43" {
		t.Errorf("remembered MediaKey = %q, want /library/metadata/43", got.MediaKey)
	}
	if got.PlayQueueItemID != "3" {
		t.Errorf("remembered PlayQueueItemID = %q, want 3", got.PlayQueueItemID)
	}
	if got.CommandID != "15" {
		t.Errorf("remembered CommandID = %q, want 15", got.CommandID)
	}
}

func TestSkipTo_RestoresPausedStateAfterRestart(t *testing.T) {
	pms := newLoopbackServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<MediaContainer size="2">
			<Video key="/library/metadata/42" ratingKey="42" playQueueItemID="2"/>
			<Video key="/library/metadata/43" ratingKey="43" playQueueItemID="3"/>
		</MediaContainer>`))
	}))
	defer pms.Close()
	u, err := url.Parse(pms.URL)
	if err != nil {
		t.Fatal(err)
	}

	fc := &fakeCore{status: core.SessionStatus{State: core.StatePaused, Position: 83000 * time.Millisecond}}
	c := NewCompanion(CompanionConfig{DeviceName: "MiSTer", DeviceUUID: "our-uuid"}, fc)
	c.rememberPlaySession(PlayMediaRequest{
		PlexServerAddress:  u.Hostname(),
		PlexServerPort:     u.Port(),
		PlexServerScheme:   "http",
		MediaKey:           "/library/metadata/42",
		ContainerKey:       "/playQueues/99",
		MediaType:          "video",
		ClientID:           "controller-uuid",
		PlexToken:          "tok",
		PlayQueueItemID:    "2",
		TranscodeSessionID: "old-transcode-id",
	})
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/player/playback/skipTo?key=%2Flibrary%2Fmetadata%2F43")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if fc.starts != 1 {
		t.Errorf("StartSession calls = %d, want 1", fc.starts)
	}
	if !fc.paused {
		t.Error("core.Pause should be called after paused skipTo restart")
	}
}

func TestRememberPlaySession_StoresLast(t *testing.T) {
	c := NewCompanion(CompanionConfig{}, &fakeCore{})
	p := PlayMediaRequest{MediaKey: "/library/metadata/7", ClientID: "c1"}
	c.rememberPlaySession(p)
	got := c.lastPlaySession()
	if got.MediaKey != "/library/metadata/7" {
		t.Errorf("MediaKey = %q, want /library/metadata/7", got.MediaKey)
	}
	if got.ClientID != "c1" {
		t.Errorf("ClientID = %q, want c1", got.ClientID)
	}
}

// TestSessionRequestFor_OnStopBroadcastsAndClearsForCrossAdapter
// is the URL-adapter precursor contract for the cross-adapter case:
// when OnStop fires for the prior Plex session and lastPlay still
// points at that session (no successor Plex playMedia interleaved),
// the closure must (1) push a stopped timeline using the captured
// PlayMediaRequest — NOT whatever Manager.Status() currently reports —
// and (2) clear c.lastPlay so the broker's next 1Hz tick doesn't keep
// pushing Plex media identity while a foreign adapter owns the session.
func TestSessionRequestFor_OnStopBroadcastsAndClearsForCrossAdapter(t *testing.T) {
	// Set up a controller endpoint and a broker pointed at it.
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
	}))
	t.Cleanup(srv.Close)

	c := NewCompanion(CompanionConfig{
		DeviceName: "MiSTer", DeviceUUID: "uuid-1", ProfileName: "Plex Home Theater",
	}, nil)
	broker := NewTimelineBroker(TimelineConfig{DeviceUUID: "uuid-1", DeviceName: "MiSTer"},
		func() core.SessionStatus { return core.SessionStatus{} })
	// playContext returns a wrong/foreign play — simulates URL adapter active.
	broker.SetPlayContextProvider(func() PlayMediaRequest {
		return PlayMediaRequest{MediaKey: "/library/metadata/wrong"}
	})
	c.SetTimeline(broker)
	u, _ := url.Parse(srv.URL)
	host, port, _ := net.SplitHostPort(u.Host)
	broker.Subscribe("client-a", host, port, "http", 0)

	// Remember a Plex play, then build a SessionRequest from it.
	// PlexServerAddress points at 127.0.0.1:1 — guaranteed-unreachable
	// loopback; StopTranscodeSession's TCP connect fails fast (refused)
	// across Linux/macOS/Windows so the test isn't gated on network
	// timeouts. Note that even if it WERE slow, the broadcast happens
	// BEFORE StopTranscodeSession in the closure (see step 4) so this
	// test would still complete deterministically.
	prior := PlayMediaRequest{
		PlexServerAddress: "127.0.0.1", PlexServerPort: "1", PlexServerScheme: "http",
		MediaKey: "/library/metadata/42", TranscodeSessionID: "tsid-1", PlexToken: "tok",
	}
	c.rememberPlaySession(prior)
	req := c.sessionRequestForPreset(prior, mustPreset(t, ""))

	// Fire OnStop synchronously (simulates Manager preempt notifying
	// the prior session). The closure body itself is synchronous — the
	// broadcast pushes happen before OnStop returns.
	req.OnStop("preempted")

	// 1. lastPlay must be cleared.
	if got := c.lastPlaySession().MediaKey; got != "" {
		t.Errorf("lastPlay not cleared: MediaKey = %q", got)
	}

	// 2. Subscriber received exactly one stopped timeline addressed to
	//    the prior media key.
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("subscriber pushes = %d, want 1", len(bodies))
	}
	if !strings.Contains(bodies[0], `key="/library/metadata/42"`) {
		t.Errorf("body did not use captured prior MediaKey: %s", bodies[0])
	}
	if strings.Contains(bodies[0], "/library/metadata/wrong") {
		t.Errorf("body leaked playContext data: %s", bodies[0])
	}
	if !strings.Contains(bodies[0], `state="stopped"`) {
		t.Errorf("body not state=stopped: %s", bodies[0])
	}
}

// TestSessionRequestFor_OnStop_CASClearNoOpsWhenLastPlayDiffers pins
// the CAS clear's contract (only zero lastPlay if MediaKey still matches
// captured). It exercises the *outcome* of the regression case from
// round-3 review — handlePlayMedia's race:
//
//  1. notifyStoppedTimeline (sync)
//  2. core.StartSession (spawns OnStop goroutine for OLD session)
//  3. rememberPlaySession(NEW)  // overwrites c.lastPlay
//  4. notifyTimeline             // broadcasts NEW
//
// — by simulating the post-race state synchronously: it calls
// rememberPlaySession(NEW) BEFORE firing OnStop. With
// clearPlaySessionIfMatches, the closure no-ops because c.lastPlay
// holds the NEW session's MediaKey. Race coverage proper requires the
// integration path through handlePlayMedia (out of scope for this
// unit test, but `go test -race` will catch concurrent unsafe access
// elsewhere).
func TestSessionRequestFor_OnStop_CASClearNoOpsWhenLastPlayDiffers(t *testing.T) {
	c := NewCompanion(CompanionConfig{
		DeviceName: "MiSTer", DeviceUUID: "uuid-1", ProfileName: "Plex Home Theater",
	}, nil)
	// No timeline broker — this test only exercises lastPlay state.

	prior := PlayMediaRequest{
		PlexServerAddress: "127.0.0.1", PlexServerPort: "1", PlexServerScheme: "http",
		MediaKey: "/library/metadata/42", TranscodeSessionID: "tsid-old", PlexToken: "tok",
	}
	c.rememberPlaySession(prior)
	req := c.sessionRequestForPreset(prior, mustPreset(t, ""))

	// Simulate handlePlayMedia step 3 happening BEFORE OnStop's clear:
	// remember a NEW session so c.lastPlay no longer matches captured.
	newer := PlayMediaRequest{
		PlexServerAddress: "127.0.0.1", PlexServerPort: "1", PlexServerScheme: "http",
		MediaKey: "/library/metadata/99", TranscodeSessionID: "tsid-new", PlexToken: "tok",
	}
	c.rememberPlaySession(newer)

	// Now fire the prior session's OnStop (simulating goroutine running
	// after rememberPlaySession). With clearPlaySessionIfMatches, this
	// must NOT wipe lastPlay because the captured MediaKey ("/library/
	// metadata/42") no longer matches c.lastPlay.MediaKey ("/library/
	// metadata/99").
	req.OnStop("preempted")

	if got := c.lastPlaySession().MediaKey; got != "/library/metadata/99" {
		t.Errorf("lastPlay MediaKey = %q, want %q (NEW session must survive prior OnStop)",
			got, "/library/metadata/99")
	}
}

// TestSessionRequestFor_OnStop_CASClearNoOpsOnSeekSameMedia covers the
// seek/setStreams race: the controller asks us to seek within the SAME
// movie, so handleSeekTo mints a fresh TranscodeSessionID but reuses
// the prior MediaKey. The flow is:
//
//  1. core.StartSession (spawns OnStop goroutine for OLD transcode)
//  2. rememberPlaySession(NEW)  // same MediaKey, new TranscodeSessionID
//  3. OnStop goroutine wakes up and runs clearPlaySessionIfMatches
//
// If clearPlaySessionIfMatches keys on MediaKey alone, the prior
// session's OnStop wipes c.lastPlay even though it now describes the
// NEW transcode — and the next timeline poll renders no key/ratingKey,
// causing controllers to lose track of the cast. The discriminator that
// actually identifies a session is TranscodeSessionID (UUID, never
// collides), so the CAS must compare on that.
func TestSessionRequestFor_OnStop_CASClearNoOpsOnSeekSameMedia(t *testing.T) {
	c := NewCompanion(CompanionConfig{
		DeviceName: "MiSTer", DeviceUUID: "uuid-1", ProfileName: "Plex Home Theater",
	}, nil)

	prior := PlayMediaRequest{
		PlexServerAddress: "127.0.0.1", PlexServerPort: "1", PlexServerScheme: "http",
		MediaKey: "/library/metadata/42", TranscodeSessionID: "tsid-old", PlexToken: "tok",
	}
	c.rememberPlaySession(prior)
	req := c.sessionRequestForPreset(prior, mustPreset(t, ""))

	// Simulate handleSeekTo step 2 — same movie, fresh transcode session.
	seek := PlayMediaRequest{
		PlexServerAddress: "127.0.0.1", PlexServerPort: "1", PlexServerScheme: "http",
		MediaKey: "/library/metadata/42", TranscodeSessionID: "tsid-new", PlexToken: "tok",
		OffsetMs: 30000,
	}
	c.rememberPlaySession(seek)

	// OLD session's OnStop fires last (after rememberPlaySession). It must
	// NOT wipe lastPlay because the live transcode is the NEW one.
	req.OnStop("preempted")

	got := c.lastPlaySession()
	if got.MediaKey != "/library/metadata/42" {
		t.Errorf("lastPlay MediaKey = %q, want /library/metadata/42 (NEW seek session must survive prior OnStop)", got.MediaKey)
	}
	if got.TranscodeSessionID != "tsid-new" {
		t.Errorf("lastPlay TranscodeSessionID = %q, want tsid-new (NEW seek session must survive prior OnStop)", got.TranscodeSessionID)
	}
}

func TestPlexCompanion_PlayMediaEmitsCastRequested(t *testing.T) {
	log := eventlog.New(16)
	fc := &fakeCore{}
	c := NewCompanion(CompanionConfig{
		DeviceName: "MiSTer",
		DeviceUUID: "our-uuid",
		EventLog:   log,
	}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	url := ts.URL + "/player/playback/playMedia?" +
		"address=192.168.1.10&port=32400&protocol=http&" +
		"key=%2Flibrary%2Fmetadata%2F42&offset=0&token=tok&type=video"
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("X-Plex-Client-Identifier", "client-1")
	req.Header.Set("X-Plex-Target-Client-Identifier", "our-uuid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status: %d", resp.StatusCode)
	}

	entries := log.Snapshot()
	if len(entries) == 0 {
		t.Fatal("expected cast-requested entry in eventlog")
	}
	e := entries[len(entries)-1]
	if e.Source != "plex" || e.Severity != eventlog.SeverityInfo {
		t.Errorf("Source/Severity: got %q/%v, want plex/Info", e.Source, e.Severity)
	}
	if !strings.Contains(e.Message, "cast-requested") {
		t.Errorf("Message: got %q, want it to contain cast-requested", e.Message)
	}
}

func TestPlexCompanion_PlayMediaPopulatesTitle(t *testing.T) {
	fc := &fakeCore{}
	c := NewCompanion(CompanionConfig{
		DeviceName: "MiSTer",
		DeviceUUID: "our-uuid",
	}, fc)
	ts := newLoopbackServer(t, c.Handler())
	defer ts.Close()

	url := ts.URL + "/player/playback/playMedia?" +
		"address=192.168.1.10&port=32400&protocol=http&" +
		"key=%2Flibrary%2Fmetadata%2F42&offset=0&token=tok&" +
		"type=video&title=S01E03+%E2%80%94+The+Lord+of+Light"
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("X-Plex-Target-Client-Identifier", "our-uuid")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status: %d", resp.StatusCode)
	}
	if got := fc.lastReq.Title; got != "S01E03 — The Lord of Light" {
		t.Errorf("Title: got %q, want %q", got, "S01E03 — The Lord of Light")
	}
}

func TestMediaKeyBasename(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"whitespace", "   ", ""},
		{"single segment", "library", "library"},
		{"trailing slash", "/library/metadata/songs/", "songs"},
		{"named basename", "/music/library/Don't Stop", "Don't Stop"},
		{"all-digit basename rejected", "/library/metadata/42", ""},
		{"all-digit single segment rejected", "12345", ""},
		{"digits-with-prefix kept", "track42", "track42"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mediaKeyBasename(tc.in); got != tc.want {
				t.Fatalf("mediaKeyBasename(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestMusicSessionRequestForPlay_SetsDisplayTiers(t *testing.T) {
	c := NewCompanion(CompanionConfig{DeviceUUID: "dev", DeviceName: "Relay"}, nil)
	p := PlayMediaRequest{Title: "Midnight City", MediaKey: "/library/metadata/1", TranscodeSessionID: "ts"}
	md := MusicMetadata{Title: "Midnight City", Artist: "M83", Album: "Hurry Up, We're Dreaming"}
	req := c.musicSessionRequestForPlay(p, md)
	if req.DisplayMetadata.Primary != "Midnight City" || req.DisplayMetadata.Secondary != "M83" || req.DisplayMetadata.Tertiary != "Hurry Up, We're Dreaming" ||
		req.DisplayMetadata.SecondaryTag != core.DisplayTagArtist || req.DisplayMetadata.TertiaryTag != core.DisplayTagAlbum {
		t.Fatalf("DisplayMetadata = %+v", req.DisplayMetadata)
	}
}
