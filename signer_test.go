package main

import (
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"testing"
	"time"
)

// 用官方 Python SDK (oci 2.195.0) 对同一 key / 日期 / 请求生成的签名做对照。
// RSA PKCS#1 v1.5 是确定性的，所以签名必须逐字节一致。
func TestSignerMatchesOfficialSDK(t *testing.T) {
	pemBytes, err := os.ReadFile("testdata/test_key.pem")
	if err != nil {
		t.Fatal(err)
	}
	key, err := ParsePrivateKey(pemBytes, "")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]string
	b, _ := os.ReadFile("testdata/python_sdk_signatures.json")
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	// 注意：Oracle 文档示例日期 "Thu, 05 Jan 2014" 实际是周日，所以这里直接设置 Date 头而不是经由 time 格式化
	s := &Signer{KeyID: "ocid1.tenancy.oc1..aaa/ocid1.user.oc1..bbb/11:22:33", Key: key, Now: func() time.Time { return time.Time{} }}

	field := func(h, name string) string {
		m := regexp.MustCompile(name + `="([^"]*)"`).FindStringSubmatch(h)
		if m == nil {
			return ""
		}
		return m[1]
	}
	cases := []struct {
		name, method, url, body string
	}{
		{"get", "GET", "https://iaas.us-phoenix-1.oraclecloud.com/20160918/instances" + qs("availabilityDomain", "Pjwf: PHX-AD-1", "compartmentId", "ocid1.compartment.oc1..x", "limit", "100"), ""},
		{"post", "POST", "https://iaas.us-phoenix-1.oraclecloud.com/20160918/instances", `{"availabilityDomain":"Pjwf:PHX-AD-1","compartmentId":"ocid1.compartment.oc1..x"}`},
		{"put", "PUT", "https://iaas.us-phoenix-1.oraclecloud.com/20160918/routeTables/ocid1.rt", `{"routeRules":[]}`},
	}
	for _, c := range cases {
		req, _ := http.NewRequest(c.method, c.url, nil)
		req.Header.Set("Date", "Thu, 05 Jan 2014 21:31:40 GMT")
		var body []byte
		if c.method != "GET" {
			body = []byte(c.body)
		}
		if err := s.Sign(req, body); err != nil {
			t.Fatal(err)
		}
		got := req.Header.Get("Authorization")
		for _, f := range []string{"signature", "headers", "keyId", "algorithm", "version"} {
			if g, w := field(got, f), field(want[c.name], f); g != w {
				t.Errorf("%s: %s 不一致\n got: %s\nwant: %s", c.name, f, g, w)
			}
		}
		if c.name == "post" && req.Header.Get("X-Content-Sha256") != want["postsha"] {
			t.Errorf("x-content-sha256 不一致")
		}
	}
}

func TestQueryEscapeRFC3986(t *testing.T) {
	if got := qs("a", "x y:z", "b", "", "c", "1"); got != "?a=x%20y%3Az&c=1" {
		t.Fatalf("got %s", got)
	}
}
