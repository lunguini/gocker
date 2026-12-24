package enginevm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lunguini/gocker/internal/mux"
)

// Daemon serves Docker's API on a socket of the Mac by passing requests to
// Docker Engine in the VM. It only changes what the VM boundary makes
// necessary: bind mount sources, published ports and host.docker.internal.
type Daemon struct {
	vm      *VM
	sup     *Supervisor
	ports   *forwarder
	files   *fileEvents // nil if turned off
	host    *hostPorts
	proxy   *httputil.ReverseProxy
	client  *http.Client
	sockets []string
	version string
	shares  atomic.Pointer[[]string] // of the running VM

	syncMu sync.Mutex
}

// NewDaemon returns a daemon for vm. The first of sockets is the one it is
// served on; containers that mount any of them get Docker Engine's socket.
func NewDaemon(vm *VM, version string, sockets []string) *Daemon {
	d := &Daemon{vm: vm, version: version, sockets: sockets}
	vm.daemonSocket = sockets[0]
	d.sup = newSupervisor(vm, d.onReady)
	d.ports = newForwarder(d.openPort, vm.logf)
	d.host = &hostPorts{changed: d.syncPorts, open: func() (mux.Stream, error) {
		return d.openPort(context.Background(), mux.KindPorts, mux.Target{})
	}}
	transport := &http.Transport{
		DialContext:        func(ctx context.Context, _, _ string) (net.Conn, error) { return d.sup.dialEngine(ctx) },
		DisableCompression: true,
		DisableKeepAlives:  true, // opening a stream is cheaper than detecting dead ones
	}
	d.client = &http.Client{Transport: transport}
	d.proxy = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme, r.Out.URL.Host, r.Out.Host = "http", "docker", "docker"
		},
		Transport:     transport,
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				writeError(w, http.StatusServiceUnavailable, err)
			}
		},
		ErrorLog: nil,
	}
	return d
}

// openPort serves connections to published ports. It never starts the VM.
func (d *Daemon) openPort(_ context.Context, kind string, t mux.Target) (mux.Stream, error) {
	d.sup.mu.Lock()
	sess := d.sup.sess
	d.sup.mu.Unlock()
	if sess == nil {
		return nil, errors.New("the Docker VM is not running")
	}
	return sess.Open(kind, t)
}

// Serve handles requests on l until ctx ends. The VM keeps running, so that a
// restarted daemon can take over.
func (d *Daemon) Serve(ctx context.Context, l net.Listener) error {
	srv := &http.Server{Handler: d, ReadHeaderTimeout: 30 * time.Second}
	go func() {
		// Containers with a restart policy should run without a first request.
		_, _ = d.sup.Session(ctx)
	}()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		// Event and log streams never finish by themselves.
		drain, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if srv.Shutdown(drain) != nil {
			_ = srv.Close()
		}
	}()
	err := srv.Serve(l)
	if errors.Is(err, http.ErrServerClosed) {
		<-stopped
		err = nil
	}
	d.sup.Close()
	d.host.follow(false)
	d.ports.closeAll()
	if d.files != nil {
		d.files.watch(nil)
	}
	return err
}

// Listen creates the daemon's socket. Whoever can connect controls the
// user's files through bind mounts, so it is for this user only.
func Listen(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	return l, os.Chmod(path, 0o600)
}

var (
	apiVersion    = regexp.MustCompile(`^/v\d+\.\d+(/|$)`)
	containerPath = regexp.MustCompile(`^/containers/([^/]+)/(start|restart)$`)
)

func (d *Daemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := apiVersion.ReplaceAllString(r.URL.Path, "/")
	switch {
	case path == statusPath:
		st := d.sup.Status()
		st.Version = d.version
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(st)
	case path == startPath && r.Method == http.MethodPost:
		st := d.sup.Kick()
		st.Version = d.version
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(st)
	case path == "/_ping" && d.sup.Status().Phase != PhaseReady:
		d.ping(w, r)
	case r.Method == http.MethodPost && path == "/containers/create":
		d.create(w, r)
	case r.Method == http.MethodPost && containerPath.MatchString(path):
		m := containerPath.FindStringSubmatch(path)
		d.start(w, r, m[1])
	case r.Header.Get("Upgrade") != "":
		d.hijack(w, r)
	default:
		d.forward(w, r)
	}
}

func (d *Daemon) forward(w http.ResponseWriter, r *http.Request) {
	// `docker build` reads progress while it still sends the context.
	_ = http.NewResponseController(w).EnableFullDuplex()
	d.proxy.ServeHTTP(w, r)
}

// engineAPI is the API version of DefaultImage.
const engineAPI = "1.57"

// ping answers for the engine while the VM starts. The docker CLI gives up on
// a ping after two seconds but waits as long as needed for the real request.
func (d *Daemon) ping(w http.ResponseWriter, r *http.Request) {
	go func() { _, _ = d.sup.Session(context.Background()) }()
	h := w.Header()
	h.Set("Api-Version", engineAPI)
	h.Set("Builder-Version", "2")
	h.Set("Docker-Experimental", "false")
	h.Set("Ostype", "linux")
	h.Set("Content-Type", "text/plain; charset=utf-8")
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, "OK")
	}
}

func (d *Daemon) create(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if _, err := d.sup.Session(r.Context()); err != nil { // sets shares
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	rewriter := createRewriter{shares: *d.shares.Load(), pending: d.vm.Spec.Shares, sockets: d.sockets}
	if body, err = rewriter.rewrite(body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.Header.Del("Content-Length")
	r.TransferEncoding = nil
	d.forward(w, r)
}

// start publishes the container's ports before it runs, and the ones Docker
// Engine picks before the client learns that it runs.
func (d *Daemon) start(w http.ResponseWriter, r *http.Request, id string) {
	container := "/containers/" + url.PathEscape(id)
	release := func() {}
	if data, status, err := d.call(r.Context(), http.MethodGet, container+"/json"); err == nil && status == http.StatusOK {
		ports, autoRemove, err := startPorts(data, d.defaultIP())
		if err == nil {
			release, err = d.ports.reserve(ports)
		}
		if err != nil {
			if autoRemove { // `docker run --rm` waits for this
				_, _, _ = d.call(r.Context(), http.MethodDelete, container)
			}
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	release = sync.OnceFunc(release)
	defer func() {
		// The start failed or the client left. Ports that no running
		// container uses must not stay taken on the Mac.
		release()
		d.syncPorts()
	}()
	d.forward(&beforeHeader{ResponseWriter: w, fn: d.syncPorts}, r)
}

func (d *Daemon) defaultIP() string {
	if d.vm.Spec.PublishAll {
		return "0.0.0.0"
	}
	return "127.0.0.1"
}

// beforeHeader runs fn once, before the response reaches the client.
type beforeHeader struct {
	http.ResponseWriter
	fn   func()
	once sync.Once
}

func (b *beforeHeader) WriteHeader(code int) {
	b.once.Do(b.fn)
	b.ResponseWriter.WriteHeader(code)
}

func (b *beforeHeader) Write(p []byte) (int, error) {
	b.once.Do(b.fn)
	return b.ResponseWriter.Write(p)
}

func (b *beforeHeader) Unwrap() http.ResponseWriter { return b.ResponseWriter }

// hijack handles attach, exec and BuildKit sessions, where the connection
// turns into a raw stream. httputil's proxy does not pass on half-closes.
func (d *Daemon) hijack(w http.ResponseWriter, r *http.Request) {
	up, err := d.sup.dialEngine(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	defer func() { _ = up.Close() }()
	out := r.Clone(r.Context())
	out.Host = "docker"
	if err := out.Write(up); err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	upReader := bufio.NewReader(up)
	resp, err := http.ReadResponse(upReader, out)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return
	}
	conn, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	defer func() { _ = conn.Close() }()
	head := &bytes.Buffer{}
	fmt.Fprintf(head, "HTTP/1.1 %s\r\n", resp.Status)
	_ = resp.Header.Write(head)
	head.WriteString("\r\n")
	if _, err := conn.Write(head.Bytes()); err != nil {
		return
	}
	mux.Relay(buffered{buf.Reader, conn}, buffered{upReader, up})
}

// buffered is a connection whose first bytes were already read into r.
type buffered struct {
	r *bufio.Reader
	net.Conn
}

func (b buffered) Read(p []byte) (int, error) { return b.r.Read(p) }

func (b buffered) CloseWrite() error { return closeWrite(b.Conn) }

func closeWrite(c net.Conn) error {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Close()
}

func (d *Daemon) call(ctx context.Context, method, path string) (body []byte, status int, err error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err = io.ReadAll(resp.Body)
	return body, resp.StatusCode, err
}

// WatchFiles turns on file events for bind mounts. command returns the
// watcher process for the given folders, see the WatchFiles function.
func (d *Daemon) WatchFiles(command func(dirs []string) *exec.Cmd) {
	d.files = &fileEvents{command: command, logf: d.vm.logf, open: func() (mux.Stream, error) {
		return d.openPort(context.Background(), mux.KindFiles, mux.Target{})
	}}
}

// syncPorts makes the Mac's listeners and the watched folders match the
// running containers.
func (d *Daemon) syncPorts() {
	d.syncMu.Lock()
	defer d.syncMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	data, status, err := d.call(ctx, http.MethodGet, "/containers/json")
	var list []runningContainer
	if err == nil && status == http.StatusOK {
		err = json.Unmarshal(data, &list)
	}
	if err != nil || status != http.StatusOK {
		d.vm.logf("listing published ports: status %d, %v", status, err)
		return
	}
	want := map[Port]bool{}
	var sources []string
	onHost := false
	for _, c := range list {
		onHost = onHost || c.HostConfig.NetworkMode == "host"
		for _, m := range c.Mounts {
			if m.Type == "bind" {
				sources = append(sources, m.Source)
			}
		}
		for _, p := range c.published() {
			want[p] = true
		}
	}
	for _, p := range d.host.follow(onHost) {
		want[Port{Proto: p.Proto, HostIP: d.defaultIP(), Port: p.Port}] = true
	}
	d.ports.sync(want)
	if d.files != nil {
		d.files.watch(watchedDirs(sources, *d.shares.Load()))
	}
}

// onReady follows a new link: ports of containers that were started by a
// restart policy, stopped by themselves, or removed.
func (d *Daemon) onReady(sess *mux.Session) error {
	var shares []string
	var err error
	for range 3 {
		if shares, err = d.vm.MountedShares(context.Background()); err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil {
		return fmt.Errorf("reading the VM's shared folders: %w", err)
	}
	d.shares.Store(&shares)
	go func() {
		for sess.Alive() {
			if err := d.followEvents(sess); err != nil && sess.Alive() {
				d.vm.logf("following container events: %v", err)
				time.Sleep(time.Second)
			}
		}
		d.sup.mu.Lock()
		gone := d.sup.sess == nil || d.sup.sess == sess
		d.sup.mu.Unlock()
		if gone {
			d.host.follow(false)
			d.ports.closeAll()
			if d.files != nil {
				d.files.watch(nil)
			}
		}
	}()
	return nil
}

func (d *Daemon) followEvents(sess *mux.Session) error {
	filters := url.QueryEscape(`{"type":["container"],"event":["start","die","unpause"]}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-sess.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	st, err := sess.Open(mux.KindDial, mux.Target{Net: "unix", Addr: engineSocket})
	if err != nil {
		return err
	}
	conn := mux.NetConn(st)
	defer func() { _ = conn.Close() }()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/events?filters="+filters, nil)
	if err != nil {
		return err
	}
	if err := req.Write(conn); err != nil {
		return err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %s", resp.Status)
	}

	// One worker, so that a burst of events causes few syncs.
	dirty := make(chan struct{}, 1)
	dirty <- struct{}{} // containers may have started before we listened
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-dirty:
				d.syncPorts()
			}
		}
	}()
	dec := json.NewDecoder(resp.Body)
	for {
		var ev json.RawMessage
		if err := dec.Decode(&ev); err != nil {
			return err
		}
		select {
		case dirty <- struct{}{}:
		default:
		}
	}
}

func writeError(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	msg := strings.TrimPrefix(err.Error(), "Error: ")
	_ = json.NewEncoder(w).Encode(map[string]string{"message": msg})
}

const (
	statusPath = "/_gocker/status"
	startPath  = "/_gocker/start"
)

// QueryStatus asks a daemon for its status. It fails if none is listening on
// the socket, or if it is another program.
func QueryStatus(ctx context.Context, socket string) (Status, error) {
	return request(ctx, socket, http.MethodGet, statusPath)
}

// RequestStart makes a daemon start the VM, or try again after a failure.
func RequestStart(ctx context.Context, socket string) (Status, error) {
	return request(ctx, socket, http.MethodPost, startPath)
}

func request(ctx context.Context, socket, method, path string) (Status, error) {
	var st Status
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}
	req, err := http.NewRequestWithContext(ctx, method, "http://gocker"+path, nil)
	if err != nil {
		return st, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return st, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&st) != nil || st.Phase == "" {
		return st, errors.New("the socket belongs to another program or an older gocker daemon")
	}
	return st, nil
}
