package migrate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Obj = map[string]any

type Engine struct {
	Host    string
	client  *http.Client
	version string
}

const dialTimeout = 5 * time.Second

func Dial(ctx context.Context, host string) (*Engine, error) {
	network, addr, err := splitHost(host)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{
		DisableCompression:  true,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     30 * time.Second,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			d := net.Dialer{Timeout: dialTimeout}
			return d.DialContext(ctx, network, addr)
		},
	}
	e := &Engine{Host: host, client: &http.Client{Transport: tr}}
	var v struct {
		APIVersion string `json:"ApiVersion"`
	}
	vctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := e.GetJSON(vctx, "/version", nil, &v); err != nil {
		e.Close()
		return nil, err
	}
	e.version = v.APIVersion
	return e, nil
}

func splitHost(host string) (string, string, error) {
	switch {
	case strings.HasPrefix(host, "unix://"):
		return "unix", strings.TrimPrefix(host, "unix://"), nil
	case strings.HasPrefix(host, "/"):
		return "unix", host, nil
	case strings.HasPrefix(host, "tcp://"):
		return "tcp", strings.TrimPrefix(host, "tcp://"), nil
	}
	return "", "", fmt.Errorf("%q is not a Docker engine's address: unix:///PATH or tcp://HOST:PORT", host)
}

func (e *Engine) Close() { e.client.CloseIdleConnections() }

type APIError struct {
	Status int
	Msg    string
}

func (e *APIError) Error() string { return e.Msg }

func IsNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

func IsConflict(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusConflict
}

func IsNotModified(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotModified
}

func (e *Engine) url(p string, q url.Values) string {
	u := "http://docker"
	if e.version != "" {
		u += "/v" + e.version
	}
	u += p
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

func (e *Engine) Do(ctx context.Context, method, p string, q url.Values, body io.Reader, ctype string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, e.url(p, q), body)
	if err != nil {
		return nil, err
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		var m struct{ Message string }
		msg := strings.TrimSpace(string(b))
		if json.Unmarshal(b, &m) == nil && m.Message != "" {
			msg = m.Message
		}
		if msg == "" {
			msg = resp.Status
		}
		return nil, &APIError{Status: resp.StatusCode, Msg: msg}
	}
	return resp, nil
}

func (e *Engine) GetJSON(ctx context.Context, p string, q url.Values, v any) error {
	resp, err := e.Do(ctx, http.MethodGet, p, q, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(v)
}

func (e *Engine) PostJSON(ctx context.Context, p string, q url.Values, body, v any) error {
	var r io.Reader
	ctype := ""
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r, ctype = bytes.NewReader(b), "application/json"
	}
	resp, err := e.Do(ctx, http.MethodPost, p, q, r, ctype)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if v == nil {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

func (e *Engine) Delete(ctx context.Context, p string, q url.Values) error {
	resp, err := e.Do(ctx, http.MethodDelete, p, q, nil, "")
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	return resp.Body.Close()
}

func (e *Engine) Info(ctx context.Context) (Obj, error) {
	var o Obj
	return o, e.GetJSON(ctx, "/info", nil, &o)
}

func (e *Engine) Attach(ctx context.Context, id string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		e.url("/containers/"+url.PathEscape(id)+"/attach", url.Values{"stream": {"1"}, "stdout": {"1"}, "stderr": {"1"}}), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		return nil, &APIError{Status: resp.StatusCode, Msg: strings.TrimSpace(string(b))}
	}
	rw, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		resp.Body.Close()
		return nil, errors.New("attach: the engine gave no stream")
	}
	return rw, nil
}

func Demux(r io.Reader, stdout, stderr io.Writer) error {
	var h [8]byte
	for {
		if _, err := io.ReadFull(r, h[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		n := int64(uint32(h[4])<<24 | uint32(h[5])<<16 | uint32(h[6])<<8 | uint32(h[7]))
		w := stdout
		if h[0] == 2 {
			w = stderr
		}
		if _, err := io.CopyN(w, r, n); err != nil {
			return err
		}
	}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func obj(v any) Obj {
	o, _ := v.(map[string]any)
	return o
}

func arr(v any) []any {
	a, _ := v.([]any)
	return a
}

func num(v any) float64 {
	f, _ := v.(float64)
	return f
}

func strs(v any) []string {
	var out []string
	for _, x := range arr(v) {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func clone(o Obj) Obj {
	c := Obj{}
	for k, v := range o {
		c[k] = v
	}
	return c
}

func labelsOf(v any) map[string]string {
	out := map[string]string{}
	for k, x := range obj(v) {
		out[k] = str(x)
	}
	return out
}
