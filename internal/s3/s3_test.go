package s3

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/validate"
)

// The "GET Object" example of AWS's Signature Version 4 documentation.
func TestSignAWSExample(t *testing.T) {
	c := Client{Target: Target{Region: "us-east-1", AccessKey: "AKIAIOSFODNN7EXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}} //nolint:gosec // G101: the example key of AWS's documentation
	req, _ := http.NewRequest("GET", "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	req.Header.Set("Range", "bytes=0-9")
	c.sign(req, emptySHA256, time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	const want = "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=host;range;x-amz-content-sha256;x-amz-date,Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41" //nolint:gosec // G101: the example of AWS's documentation
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestValidate(t *testing.T) {
	good := Target{Endpoint: "https://s3.example.com", Region: "us-east-1", Bucket: "my-bucket", Prefix: "hanrel/a", AccessKey: "AK", SecretKey: "0123456789"}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Target){
		"http":              func(x *Target) { x.Endpoint = "http://s3.example.com" },
		"path":              func(x *Target) { x.Endpoint = "https://s3.example.com/x" },
		"slash":             func(x *Target) { x.Endpoint = "https://s3.example.com/" },
		"userinfo":          func(x *Target) { x.Endpoint = "https://a:b@s3.example.com" },
		"query":             func(x *Target) { x.Endpoint = "https://s3.example.com?x" },
		"no host":           func(x *Target) { x.Endpoint = "https://" },
		"newline":           func(x *Target) { x.Endpoint = "https://s3.example.com\n" },
		"bucket path":       func(x *Target) { x.Bucket = "a/b" },
		"bucket dots":       func(x *Target) { x.Bucket = "a..b" },
		"prefix up":         func(x *Target) { x.Prefix = "../other" },
		"prefix end":        func(x *Target) { x.Prefix = "a/" },
		"prefix percent":    func(x *Target) { x.Prefix = "a%2f" },
		"region":            func(x *Target) { x.Region = "us/east" },
		"access key":        func(x *Target) { x.AccessKey = "a b" },
		"secret line break": func(x *Target) { x.SecretKey = "01234567\n9" },
	} {
		x := good
		change(&x)
		if err := x.Validate(); !errors.Is(err, validate.ErrInvalid) || strings.Contains(err.Error(), x.SecretKey) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The real client never opens a connection to an address that is not public,
// whatever the name, and never follows a redirect.
func TestHTTPClientSSRF(t *testing.T) {
	hits := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":"):]
	for _, host := range []string{"127.0.0.1", "localhost", "[::1]", "0.0.0.0", "169.254.169.254", "10.0.0.1", "[::ffff:127.0.0.1]", "[fd00:ec2::254]"} {
		tg := Target{Endpoint: "https://" + host + port, Region: "r", Bucket: "bucket", AccessKey: "AK", SecretKey: "0123456789"}
		_, err := Client{Target: tg, HTTP: HTTPClient()}.Get(context.Background(), tg.URL("x"))
		if err == nil || !strings.Contains(err.Error(), "not a public address") {
			t.Errorf("%s: %v", host, err)
		}
	}
	if hits != 0 {
		t.Fatalf("%d requests arrived", hits)
	}
	if err := HTTPClient().CheckRedirect(nil, nil); err == nil {
		t.Fatal("redirects are followed")
	}
}

func TestObjects(t *testing.T) {
	stored := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sum := sha256.Sum256(b)
		if r.Header.Get("X-Amz-Content-Sha256") != hex.EncodeToString(sum[:]) || !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AK/") {
			w.WriteHeader(403)
			_, _ = io.WriteString(w, "<Error><Code>SignatureDoesNotMatch</Code><Message>internal detail</Message></Error>")
			return
		}
		switch r.Method {
		case "PUT":
			stored[r.URL.Path] = string(b)
		case "GET":
			if _, ok := stored[r.URL.Path]; !ok {
				w.WriteHeader(404)
				return
			}
			_, _ = io.WriteString(w, stored[r.URL.Path])
		case "DELETE":
			if _, ok := stored[r.URL.Path]; !ok {
				w.WriteHeader(404)
				return
			}
			delete(stored, r.URL.Path)
			w.WriteHeader(204)
		}
	}))
	defer srv.Close()
	c := Client{Target: Target{Endpoint: srv.URL, Region: "r", Bucket: "bucket", Prefix: "p", AccessKey: "AK", SecretKey: "0123456789"}, HTTP: srv.Client()}
	ctx := context.Background()
	u := c.Target.URL("a/b.dump")
	sum := sha256.Sum256([]byte("data"))
	if err := c.Put(ctx, u, strings.NewReader("data"), 4, hex.EncodeToString(sum[:])); err != nil || stored["/bucket/p/a/b.dump"] != "data" {
		t.Fatalf("put: %v, %v", err, stored)
	}
	r, err := c.Get(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(r); string(b) != "data" || r.Close() != nil {
		t.Fatalf("get: %q", b)
	}
	err = c.Put(ctx, u, strings.NewReader("other"), 5, hex.EncodeToString(sum[:]))
	if err == nil || !strings.Contains(err.Error(), "403 SignatureDoesNotMatch") || strings.Contains(err.Error(), "internal detail") {
		t.Fatalf("bad put: %v", err)
	}
	for range 2 {
		if err := c.Delete(ctx, u); err != nil {
			t.Fatalf("delete: %v", err)
		}
	}
	if err := c.Put(ctx, u, nil, MaxObject+1, ""); err == nil {
		t.Fatal("an object over the limit was sent")
	}
	// An object recorded under an earlier target never gets this one's credentials.
	if _, err := c.Get(ctx, "https://elsewhere.example/bucket/x"); err == nil {
		t.Fatal("signed a request to another host")
	}
}
