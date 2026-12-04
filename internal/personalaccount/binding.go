// Package personalaccount binds one authorized local Host instance to an
// existing server admission. Neither the login token nor database DSN enter Host.
package personalaccount

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	wire "github.com/36Dge/yijie-agent-host/internal/contracts/personalexecution"
	credits "github.com/36Dge/yijie-agent-host/internal/contracts/turncredits"
	"github.com/google/uuid"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

var unavailable = errors.New("personal host binding unavailable")

type Client struct {
	http       *http.Client
	rootSHA256 string
}

// RootSHA256 identifies the CA already verified for this account at startup.
func (c *Client) RootSHA256() string { return c.rootSHA256 }

func privateFile(p string) ([]byte, error) {
	f, e := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if e != nil {
		return nil, unavailable
	}
	defer f.Close()
	info, e := f.Stat()
	if e != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() < 1 || info.Size() > 32768 {
		return nil, unavailable
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() || stat.Nlink != 1 {
		return nil, unavailable
	}
	b, e := io.ReadAll(io.LimitReader(f, 32769))
	if e != nil || len(b) > 32768 {
		return nil, unavailable
	}
	return b, nil
}
func New(home string, instance uuid.UUID) (*Client, error) {
	if os.Getenv("YIJIE_ENV") != "local" || os.Getenv("YIJIE_LOGIN_PROFILE") != "phone_sms" || os.Getenv("YIJIE_LOCAL_PROFILE") != "" || instance == uuid.Nil || !filepath.IsAbs(home) || filepath.Clean(home) != home {
		return nil, unavailable
	}
	ca, e := privateFile(filepath.Join(home, "ca.pem"))
	if e != nil {
		return nil, e
	}
	pin, e := privateFile(filepath.Join(home, "ca.sha256"))
	if e != nil {
		return nil, e
	}
	sum := sha256.Sum256(ca)
	if hex.EncodeToString(sum[:]) != strings.TrimSpace(string(pin)) {
		return nil, unavailable
	}
	dir := filepath.Join(home, "host-identities", instance.String())
	real, e := filepath.EvalSymlinks(dir)
	if e != nil || real != dir {
		return nil, unavailable
	}
	crt, e := privateFile(filepath.Join(dir, "host.pem"))
	if e != nil {
		return nil, e
	}
	key, e := privateFile(filepath.Join(dir, "host.key"))
	if e != nil {
		return nil, e
	}
	defer clear(key)
	pair, e := tls.X509KeyPair(crt, key)
	if e != nil {
		return nil, unavailable
	}
	leaf, e := x509.ParseCertificate(pair.Certificate[0])
	if e != nil || len(leaf.URIs) != 1 || leaf.URIs[0].String() != "spiffe://yijie.local/feat-178/host/"+instance.String() {
		return nil, unavailable
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, unavailable
	}
	if _, e = leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); e != nil {
		return nil, unavailable
	}
	tr := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, Certificates: []tls.Certificate{pair}}}
	return &Client{http: &http.Client{Transport: tr, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, rootSHA256: hex.EncodeToString(sum[:])}, nil
}
func (c *Client) call(ctx context.Context, id uuid.UUID, operation string, body []byte, status int, out any) error {
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, "https://localhost:19444/internal/v1/personal-sends/"+id.String()+"/"+operation, bytes.NewReader(body))
	if e != nil {
		return unavailable
	}
	req.Header.Set("Content-Type", "application/json")
	res, e := c.http.Do(req)
	if e != nil {
		return unavailable
	}
	defer res.Body.Close()
	if res.StatusCode != status || res.Header.Get("Cache-Control") != "no-store" {
		return unavailable
	}
	if out != nil {
		dec := json.NewDecoder(io.LimitReader(res.Body, 16384))
		dec.DisallowUnknownFields()
		if e = dec.Decode(out); e != nil {
			return unavailable
		}
		if dec.Decode(&struct{}{}) != io.EOF {
			return unavailable
		}
	}
	return nil
}
func (c *Client) Claim(ctx context.Context, id uuid.UUID) (wire.ClaimResult, error) {
	var out wire.ClaimResult
	e := c.call(ctx, id, "claim", nil, 200, &out)
	if e != nil || !out.State.Valid() || out.AllowDispatch && out.State != "dispatching" {
		return wire.ClaimResult{}, unavailable
	}
	return out, nil
}

func (c *Client) Close() { c.http.CloseIdleConnections() }

func (c *Client) MarkUnknown(ctx context.Context, send uuid.UUID) error {
	return c.Observe(ctx, send, wire.DispatchObservation{Outcome: "unknown"})
}

func (c *Client) Observe(ctx context.Context, id uuid.UUID, observation wire.DispatchObservation) error {
	body, err := json.Marshal(observation)
	if err != nil {
		return err
	}
	return c.call(ctx, id, "outcome", body, http.StatusNoContent, nil)
}

func (c *Client) Confirm(ctx context.Context, send, thread, turn uuid.UUID) error {
	return c.Observe(ctx, send, wire.DispatchObservation{Outcome: "confirmed", ThreadId: &thread, TurnId: &turn})
}

func (c *Client) PostCredit(ctx context.Context, send uuid.UUID, event credits.CreditEvent) error {
	body, err := json.Marshal(event)
	if err != nil {
		return err
	}
	return c.call(ctx, send, "events", body, http.StatusNoContent, nil)
}

// QualifyBinding exercises the real claimant, explicitly ending before a native
// turn is sent. It cannot close another claimant's earlier dispatch attempt.
func QualifyBinding(ctx context.Context, source io.Reader, dest io.Writer) error {
	instance, e := uuid.Parse(os.Getenv("YIJIE_PERSONAL_HOST_INSTANCE"))
	if e != nil {
		return unavailable
	}
	raw, e := io.ReadAll(io.LimitReader(source, 39))
	if e != nil {
		return unavailable
	}
	id, e := uuid.Parse(strings.TrimSpace(string(raw)))
	if e != nil || id == uuid.Nil || len(raw) > 37 {
		return unavailable
	}
	c, e := New(os.Getenv("YIJIE_PERSONAL_HOME"), instance)
	if e != nil {
		return e
	}
	defer c.http.CloseIdleConnections()
	result, e := c.Claim(ctx, id)
	if e != nil {
		return e
	}
	if result.AllowDispatch {
		b, e := json.Marshal(wire.DispatchObservation{Outcome: "closed"})
		if e != nil {
			return e
		}
		if e = c.call(ctx, id, "outcome", b, 204, nil); e != nil {
			return e
		}
	} else if result.State != "closed" {
		return unavailable
	}
	return json.NewEncoder(dest).Encode(map[string]bool{"bound": true, "native_turn_started": false})
}
