// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// What a board may ask the registry through the tunnel: a board that runs apps only pulls, the builder board also pushes during its build. Neither can delete.
var (
	pullMethods = []string{http.MethodGet, http.MethodHead}
	pushMethods = []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch}
)

// gate is the registry as a board reaches it through the tunnel: the allowed methods pass to the registry, every other one is refused.
type gate struct {
	ln  net.Listener
	srv *http.Server
}

// serve listens on a fresh loopback port of the developer machine, for as long as the turn lasts.
func (h *Host) serve(methods []string) (*gate, error) {
	target, err := url.Parse(h.url)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(target)
		// The registry answers an upload with a URL built from the host it was asked as: the board's end of the tunnel, the only one the board reaches.
		r.Out.Host = r.In.Host
	}}
	allow := strings.Join(methods, ", ")
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !slices.Contains(methods, r.Method) {
			w.Header().Set("Allow", allow)
			http.Error(w, "the registry refuses "+r.Method+" from a board", http.StatusMethodNotAllowed)
			return
		}
		proxy.ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	return &gate{ln: ln, srv: srv}, nil
}

// Port is the loopback port the board's tunnel forwards to.
func (g *gate) Port() string { return strconv.Itoa(g.ln.Addr().(*net.TCPAddr).Port) }

// Close stops serving; connections in flight are cut, the turn is over.
func (g *gate) Close() { _ = g.srv.Close() }
