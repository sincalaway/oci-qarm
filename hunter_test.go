package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeOCI 模拟 OCI API：前几次容量不足/限流/网络断开，最后成功。
type fakeOCI struct {
	mu        sync.Mutex
	launches  []string // 每次 launch 的 AD
	tokens    []string
	lists     int
	script    []int // 每次 launch 的返回：500=容量不足 429=限流 0=断连 200=成功
	instances []Instance
}

func (f *fakeOCI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.HasPrefix(r.Header.Get("Authorization"), `Signature version="1"`) {
		w.WriteHeader(401)
		io.WriteString(w, `{"code":"NotAuthenticated","message":"no sig"}`)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/20160918")
	switch {
	case p == "/availabilityDomains":
		io.WriteString(w, `[{"name":"xx:AP-TOKYO-1-AD-1"},{"name":"xx:AP-TOKYO-1-AD-2"}]`)
	case p == "/subnets":
		io.WriteString(w, `[{"id":"ocid1.subnet.priv","prohibitPublicIpOnVnic":true,"lifecycleState":"AVAILABLE"},{"id":"ocid1.subnet.pub","displayName":"pub","lifecycleState":"AVAILABLE"}]`)
	case p == "/images":
		if r.URL.Query().Get("shape") != "VM.Standard.A1.Flex" {
			io.WriteString(w, `[]`)
			return
		}
		io.WriteString(w, `[{"id":"ocid1.image.ubuntu","displayName":"Canonical-Ubuntu-24.04-aarch64"}]`)
	case p == "/instances" && r.Method == "GET":
		f.lists++
		json.NewEncoder(w).Encode(f.instances)
	case p == "/instances" && r.Method == "POST":
		var d LaunchDetails
		json.NewDecoder(r.Body).Decode(&d)
		if d.ShapeConfig == nil || d.ShapeConfig.Ocpus != 2 || d.Metadata["ssh_authorized_keys"] == "" || d.CreateVnicDetails["subnetId"] != "ocid1.subnet.pub" {
			w.WriteHeader(400)
			io.WriteString(w, `{"code":"InvalidParameter","message":"bad body"}`)
			return
		}
		f.launches = append(f.launches, d.AvailabilityDomain)
		f.tokens = append(f.tokens, r.Header.Get("opc-retry-token"))
		code := 200
		if len(f.script) > 0 {
			code, f.script = f.script[0], f.script[1:]
		}
		switch code {
		case 500:
			w.WriteHeader(500)
			io.WriteString(w, `{"code":"InternalError","message":"Out of host capacity."}`)
		case 429:
			w.WriteHeader(429)
			io.WriteString(w, `{"code":"TooManyRequests","message":"Too many requests for the user"}`)
		case 502:
			w.WriteHeader(502)
			io.WriteString(w, `{"code":"BadGateway","message":"upstream"}`)
		default:
			in := Instance{ID: "ocid1.instance.new", DisplayName: d.DisplayName, Shape: d.Shape, LifecycleState: "PROVISIONING", AvailabilityDomain: d.AvailabilityDomain}
			f.instances = append(f.instances, in)
			json.NewEncoder(w).Encode(in)
		}
	case strings.HasPrefix(p, "/instances/"):
		io.WriteString(w, `{"id":"ocid1.instance.new","lifecycleState":"RUNNING"}`)
	case p == "/vnicAttachments":
		io.WriteString(w, `[{"vnicId":"ocid1.vnic.1","lifecycleState":"ATTACHED"}]`)
	case strings.HasPrefix(p, "/vnics/"):
		io.WriteString(w, `{"publicIp":"203.0.113.7","privateIp":"10.0.0.2"}`)
	default:
		w.WriteHeader(404)
		io.WriteString(w, `{"code":"NotAuthorizedOrNotFound","message":"`+p+`"}`)
	}
}

func newTestHunter(t *testing.T, f *fakeOCI) (*Hunter, *strings.Builder) {
	t.Helper()
	dir := t.TempDir()
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	pub := filepath.Join(dir, "id.pub")
	os.WriteFile(pub, []byte("ssh-ed25519 AAAAC3Nza test@x\n"), 0o644)
	pemBytes, _ := os.ReadFile("testdata/test_key.pem")
	key, _ := ParsePrivateKey(pemBytes, "")
	prof := &OCIProfile{Tenancy: "ocid1.tenancy.t", User: "u", Fingerprint: "f", Region: "ap-tokyo-1", Key: key}

	t.Setenv("SSH_KEY_FILE", pub)
	t.Setenv("INTERVAL", "0.01")
	t.Setenv("MAX_BACKOFF", "0.05")
	t.Setenv("JITTER", "0")
	t.Setenv("STATE_FILE", filepath.Join(dir, "state.json"))
	t.Setenv("RESULT_FILE", filepath.Join(dir, "result.json"))
	cfg, err := LoadConfig("", false)
	if err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	log := &Logger{w: &buf}
	cli := NewClient(prof, "", srv.URL)
	cli.HTTP = srv.Client()
	return &Hunter{cfg: cfg, cli: cli, tenant: prof.Tenancy, region: prof.Region, log: log,
		notify: NewNotifier(cfg, log.Printf), state: LoadState(cfg.StateFile), badADs: map[string]int{}}, &buf
}

func TestHuntUntilSuccess(t *testing.T) {
	f := &fakeOCI{script: []int{500, 429, 500, 502, 500, 200}}
	h, buf := newTestHunter(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := h.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	if h.cfg.SubnetID != "ocid1.subnet.pub" {
		t.Fatalf("应选公共子网，得到 %s", h.cfg.SubnetID)
	}
	// 缩短等待 IP 的轮询
	if err := h.Run(ctx); err != nil {
		t.Fatalf("%v\n%s", err, buf.String())
	}
	if len(f.launches) != 6 {
		t.Fatalf("launch 次数 %d", len(f.launches))
	}
	// AD 轮换
	if f.launches[0] == f.launches[1] {
		t.Errorf("AD 没有轮换: %v", f.launches)
	}
	// 502 之后应以同一 token、同一 AD 重放
	if f.tokens[3] != f.tokens[4] || f.launches[3] != f.launches[4] {
		t.Errorf("不确定结果后未用同一 token 重放: %v %v", f.tokens, f.launches)
	}
	if f.tokens[0] == f.tokens[1] {
		t.Errorf("正常尝试应使用新 token")
	}
	// 已有实例检查：启动 1 次 + 502 后 1 次，而不是每次都查
	if f.lists != 2 {
		t.Errorf("实例列表查询 %d 次，期望 2", f.lists)
	}
	if h.state.Attempts != 6 || h.state.Capacity != 3 || h.state.RateLimited != 1 {
		t.Errorf("统计错误: %+v", h.state)
	}
	res, _ := os.ReadFile(h.cfg.ResultFile)
	if !strings.Contains(string(res), "203.0.113.7") {
		t.Errorf("result.json 缺少 IP: %s", res)
	}
	t.Log(buf.String())
}

func TestExitsWhenInstanceExists(t *testing.T) {
	f := &fakeOCI{instances: []Instance{{DisplayName: "old", Shape: "VM.Standard.A1.Flex", LifecycleState: "RUNNING"}}}
	h, _ := newTestHunter(t, f)
	ctx := context.Background()
	if err := h.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.Run(ctx); err != nil || len(f.launches) != 0 {
		t.Fatalf("应直接退出: err=%v launches=%d", err, len(f.launches))
	}
}

func TestMicroDoesNotBlockA1(t *testing.T) {
	// 原版：只要有任何实例（比如免费的 E2.1.Micro）就退出；这里默认只看同机型
	f := &fakeOCI{instances: []Instance{{DisplayName: "micro", Shape: "VM.Standard.E2.1.Micro", LifecycleState: "RUNNING"}}}
	h, _ := newTestHunter(t, f)
	ctx := context.Background()
	if err := h.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.Run(ctx); err != nil || len(f.launches) != 1 {
		t.Fatalf("应继续抢 A1: err=%v launches=%d", err, len(f.launches))
	}
}

func TestAuthFailureIsFatal(t *testing.T) {
	f := &fakeOCI{}
	h, _ := newTestHunter(t, f)
	ctx := context.Background()
	if err := h.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	h.cli.Signer.KeyID = "x"
	h.cli.UserAgent = "x"
	// 让服务端拒绝：去掉签名
	h.cli.HTTP.Transport = stripAuth{h.cli.HTTP.Transport}
	if err := h.Run(ctx); err == nil || h.exitCode != 2 {
		t.Fatalf("应致命退出: %v code=%d", err, h.exitCode)
	}
}

type stripAuth struct{ rt http.RoundTripper }

func (s stripAuth) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Del("Authorization")
	return s.rt.RoundTrip(r)
}
