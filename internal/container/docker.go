package container

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// APIVersion is the Docker Engine API version every request asks for.
// Docker 29 accepts 1.40 to 1.55; Podman 6's compatible API accepts up to
// 1.44.
const APIVersion = "v1.44"

// StopTimeout is how long a container gets to stop after SIGTERM before the
// engine kills it.
const StopTimeout = 10 * time.Second

// Docker is the container engine behind a Docker Engine API socket: Docker's
// own or rootless Podman's.
type Docker struct {
	// Socket is the path of the API's Unix socket.
	Socket string

	once sync.Once
	http *http.Client

	hostNetMu    sync.Mutex
	hostNetKnown bool
	hostNetOK    bool
}

// NewDocker returns the engine whose API listens on the Unix socket at path.
func NewDocker(socket string) *Docker {
	return &Docker{Socket: socket}
}

func (e *Docker) client() *http.Client {
	e.once.Do(func() {
		e.http = &http.Client{Transport: &http.Transport{
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 32,
			IdleConnTimeout:     90 * time.Second,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", e.Socket)
			},
		}}
	})
	return e.http
}

// apiError is a non-2xx answer from the engine.
type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("container engine: %s (HTTP %d)", e.message, e.status)
}

func isStatus(err error, status int) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.status == status
}

// answered reports whether err, from do, tells what became of the request:
// the engine refused it, or was never reached. Otherwise the engine may have
// carried it out, or may still.
func answered(err error) bool {
	var ae *apiError
	var oe *net.OpError
	return errors.As(err, &ae) || errors.As(err, &oe) && oe.Op == "dial"
}

// do sends one request. A non-nil out is decoded from the JSON response;
// otherwise the body is drained, which for an image pull waits for the pull.
func (e *Docker) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	u := "http://engine/" + APIVersion + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.client().Do(req)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return err
		}
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotModified {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var msg struct{ Message string }
		if json.Unmarshal(data, &msg) != nil || msg.Message == "" {
			msg.Message = strings.TrimSpace(string(data))
		}
		return &apiError{status: resp.StatusCode, message: msg.Message}
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	_, err = io.Copy(io.Discard, resp.Body)
	return err
}

// Ping checks that the engine answers.
func (e *Docker) Ping(ctx context.Context) error {
	return e.do(ctx, http.MethodGet, "/_ping", nil, nil, nil)
}

type engineInfo struct {
	OperatingSystem string   `json:"OperatingSystem"`
	OSType          string   `json:"OSType"`
	ServerVersion   string   `json:"ServerVersion"`
	SecurityOptions []string `json:"SecurityOptions"`
}

type engineVersion struct {
	Components []struct {
		Name string `json:"Name"`
	} `json:"Components"`
}

// SupportsHostNetwork reports whether containers started with
// NetworkMode: "host" share Barn's host loopback namespace. Transient or
// cancelled /info or /version calls return an error without poisoning the
// cached result.
func (e *Docker) SupportsHostNetwork(ctx context.Context) (bool, error) {
	if runtime.GOOS != "linux" {
		return false, nil
	}
	e.hostNetMu.Lock()
	if e.hostNetKnown {
		ok := e.hostNetOK
		e.hostNetMu.Unlock()
		return ok, nil
	}
	e.hostNetMu.Unlock()

	var info engineInfo
	if err := e.do(ctx, http.MethodGet, "/info", nil, nil, &info); err != nil {
		return false, err
	}
	var ver engineVersion
	if err := e.do(ctx, http.MethodGet, "/version", nil, nil, &ver); err != nil {
		return false, err
	}

	ok := supportsHostNetworkInfo(runtime.GOOS, info, ver)
	e.hostNetMu.Lock()
	e.hostNetKnown = true
	e.hostNetOK = ok
	e.hostNetMu.Unlock()
	return ok, nil
}

func supportsHostNetworkInfo(goos string, info engineInfo, ver engineVersion) bool {
	if goos != "linux" {
		return false
	}
	if strings.Contains(strings.ToLower(info.OperatingSystem), "docker desktop") {
		return false
	}
	if info.OSType != "" && strings.ToLower(info.OSType) != "linux" {
		return false
	}
	isPodman := false
	for _, c := range ver.Components {
		if strings.Contains(strings.ToLower(c.Name), "podman") {
			isPodman = true
			break
		}
	}
	if isPodman {
		return true
	}
	rootless := false
	for _, opt := range info.SecurityOptions {
		low := strings.ToLower(opt)
		if strings.Contains(low, "userns") {
			// Docker refuses --network=host when userns-remap is enabled.
			return false
		}
		if strings.Contains(low, "rootless") {
			rootless = true
		}
	}
	if rootless {
		// Rootless Docker before 29.5 runs --network=host inside RootlessKit's
		// network namespace rather than the host loopback namespace.
		major, minor, ok := parseMajorMinor(info.ServerVersion)
		if !ok || major < 29 || (major == 29 && minor < 5) {
			return false
		}
	}
	return true
}

func parseMajorMinor(v string) (major, minor int, ok bool) {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	parts := strings.Split(v, ".")
	if len(parts) < 2 {
		return 0, 0, false
	}
	maj, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, false
	}
	minStr := parts[1]
	for i := 0; i < len(minStr); i++ {
		if minStr[i] < '0' || minStr[i] > '9' {
			minStr = minStr[:i]
			break
		}
	}
	minVal, err := strconv.Atoi(minStr)
	if err != nil {
		return 0, 0, false
	}
	return maj, minVal, true
}

func (e *Docker) Pull(ctx context.Context, image string) error {
	err := e.do(ctx, http.MethodGet, "/images/"+image+"/json", nil, nil, nil)
	if !isStatus(err, http.StatusNotFound) {
		return err
	}
	return e.pull(ctx, image)
}

// pull pulls image. The engine streams progress as JSON lines and reports a
// failed pull in the stream, after a 200.
func (e *Docker) pull(ctx context.Context, image string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://engine/"+APIVersion+"/images/create?"+url.Values{"fromImage": {image}}.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := e.client().Do(req)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return err
		}
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return fmt.Errorf("pulling %s: %s", image, strings.TrimSpace(string(data)))
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var msg struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(sc.Bytes(), &msg) == nil && msg.Error != "" {
			return fmt.Errorf("pulling %s: %s", image, msg.Error)
		}
	}
	return sc.Err()
}

// inspected is the part of a container inspection Barn reads.
type inspected struct {
	ID     string `json:"Id"`
	Config struct {
		Image  string
		Labels map[string]string
	}
	State struct {
		Running bool
	}
	NetworkSettings struct {
		Ports map[string][]struct {
			HostIp   string
			HostPort string
		}
	}
}

func (e *Docker) inspect(ctx context.Context, name string) (inspected, error) {
	var c inspected
	err := e.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(name)+"/json", nil, nil, &c)
	return c, err
}

// hostAddr is where port is published, from an inspection. For host-network
// containers (which have no PortBindings), Barn records each logical port's
// direct host:port address in container labels.
func hostAddr(c inspected, port int) (string, bool) {
	if addr := c.Config.Labels[portLabelPrefix+strconv.Itoa(port)]; addr != "" {
		return addr, true
	}
	for _, b := range c.NetworkSettings.Ports[strconv.Itoa(port)+"/tcp"] {
		if b.HostPort != "" {
			host := b.HostIp
			if host == "" || host == "0.0.0.0" {
				host = "127.0.0.1"
			}
			return net.JoinHostPort(host, b.HostPort), true
		}
	}
	return "", false
}

func isBarnContainer(c inspected, expectedService string) bool {
	if c.Config.Labels[imageLabel] == "" && c.Config.Labels[specLabel] == "" && c.Config.Labels["dev.getbarn.service"] == "" {
		return false
	}
	if expectedService != "" {
		if got := c.Config.Labels["dev.getbarn.service"]; got != expectedService {
			return false
		}
	}
	return true
}

func (e *Docker) InspectService(ctx context.Context, name, expectedService string, port int) (string, string, bool, error) {
	c, err := e.inspect(ctx, name)
	if isStatus(err, http.StatusNotFound) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	if !isBarnContainer(c, expectedService) {
		return "", "", false, fmt.Errorf("container %s already exists and wasn't created by Barn; remove or rename it first", name)
	}
	if !c.State.Running {
		return c.ID, "", false, nil
	}
	addr, _ := hostAddr(c, port)
	return c.ID, addr, true, nil
}

func (e *Docker) Running(ctx context.Context, name string, port int) (string, bool, error) {
	_, addr, running, err := e.InspectService(ctx, name, "", port)
	return addr, running, err
}

// SpecMatches reports whether an existing Barn-managed container matches
// spec's image, Service ownership label, and runtime fingerprint.
func (e *Docker) SpecMatches(ctx context.Context, spec Spec) (bool, error) {
	c, err := e.inspect(ctx, spec.Name)
	if isStatus(err, http.StatusNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !isBarnContainer(c, spec.Labels["dev.getbarn.service"]) {
		return false, fmt.Errorf("container %s already exists and wasn't created by Barn; remove or rename it first", spec.Name)
	}
	return createdFrom(c) == spec.Image && c.Config.Labels[specLabel] == specFingerprint(spec), nil
}

// imageLabel records the image a container was created from, as Start was
// given it: engines may report Config.Image differently, such as by ID.
// specLabel hashes the container's runtime config (image, network mode,
// bound host ports, env, command) so updating an Engine's flags or switching
// network/proxy mode recreates the container while keeping its volume.
// portLabelPrefix records logical container port → host:port for host-network
// containers where NetworkSettings.Ports is empty.
const (
	imageLabel      = "dev.getbarn.image"
	specLabel       = "dev.getbarn.spec"
	portLabelPrefix = "dev.getbarn.port."
)

// specFingerprint hashes the fields of spec that require container recreation
// when changed.
func specFingerprint(spec Spec) string {
	b, _ := json.Marshal(struct {
		Image        string
		NetworkMode  string
		Host         string
		HostPort     int
		HostWebPort  int
		Port         int
		ExtraPorts   []int
		Volume       string
		VolumeTarget string
		Env          []string
		Cmd          []string
	}{
		Image:        spec.Image,
		NetworkMode:  spec.NetworkMode,
		Host:         spec.Host,
		HostPort:     spec.HostPort,
		HostWebPort:  spec.HostWebPort,
		Port:         spec.Port,
		ExtraPorts:   spec.ExtraPorts,
		Volume:       spec.Volume,
		VolumeTarget: spec.VolumeTarget,
		Env:          spec.Env,
		Cmd:          spec.Cmd,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

// createdFrom is the image the inspected container was created from.
func createdFrom(c inspected) string {
	if image, ok := c.Config.Labels[imageLabel]; ok {
		return image
	}
	return c.Config.Image
}

func (e *Docker) Start(ctx context.Context, spec Spec) (string, error) {
	_, addr, err := e.StartVerified(ctx, spec)
	return addr, err
}

func (e *Docker) StartVerified(ctx context.Context, spec Spec) (string, string, error) {
	pulled := false
	wantSpec := specFingerprint(spec)
	wantService := spec.Labels["dev.getbarn.service"]
	matchesSpec := func(c inspected) bool {
		return createdFrom(c) == spec.Image && c.Config.Labels[specLabel] == wantSpec
	}

	var c inspected
	var targetID string
	for attempt := range 2 {
		insp, err := e.inspect(ctx, spec.Name)
		exists := err == nil
		if err != nil && !isStatus(err, http.StatusNotFound) {
			return "", "", err
		}
		if exists && !isBarnContainer(insp, wantService) {
			return "", "", fmt.Errorf("container %s already exists and wasn't created by Barn; remove or rename it first", spec.Name)
		}
		if exists && !matchesSpec(insp) {
			// Created from another image or container spec (flags, network
			// mode, host port): pull the image first if changed, so the Service
			// is never without a container for long, then gracefully stop a
			// running container before removing it (preserving its named volume
			// cleanly instead of force-killing a live database).
			if createdFrom(insp) != spec.Image && !pulled {
				if err := e.Pull(ctx, spec.Image); err != nil {
					return "", "", err
				}
				pulled = true
			}
			id := cmp.Or(insp.ID, spec.Name)
			if insp.State.Running {
				if err := e.stopByID(ctx, id); err != nil {
					return "", "", fmt.Errorf("stopping container %s before recreating it: %w", spec.Name, err)
				}
			}
			err := e.do(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id), nil, nil, nil)
			if err != nil && !isStatus(err, http.StatusNotFound) {
				return "", "", fmt.Errorf("removing container %s to recreate it: %w", spec.Name, err)
			}
			exists = false
		}
		if exists {
			c = insp
			targetID = cmp.Or(insp.ID, spec.Name)
			break
		}
		if !pulled {
			if err := e.Pull(ctx, spec.Image); err != nil {
				return "", "", err
			}
			pulled = true
		}
		createdID, err := e.create(ctx, spec)
		if isStatus(err, http.StatusConflict) {
			// Another creator raced us: reinspect and apply the full Barn
			// ownership, image, and spec fingerprint validation before adopting
			// or recreating the conflicting container.
			insp, err = e.inspect(ctx, spec.Name)
			if err != nil {
				return "", "", fmt.Errorf("inspecting conflicting container %s: %w", spec.Name, err)
			}
			if !isBarnContainer(insp, wantService) {
				return "", "", fmt.Errorf("container %s already exists and wasn't created by Barn; remove or rename it first", spec.Name)
			}
			if !matchesSpec(insp) {
				if attempt == 0 {
					id := cmp.Or(insp.ID, spec.Name)
					if insp.State.Running {
						if err := e.stopByID(ctx, id); err != nil {
							return "", "", fmt.Errorf("stopping conflicting container %s: %w", spec.Name, err)
						}
					}
					if err := e.do(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id), nil, nil, nil); err != nil && !isStatus(err, http.StatusNotFound) {
						return "", "", fmt.Errorf("removing conflicting container %s: %w", spec.Name, err)
					}
					continue
				}
				return "", "", fmt.Errorf("conflicting container %s does not match the requested spec", spec.Name)
			}
			c = insp
			targetID = cmp.Or(insp.ID, spec.Name)
			break
		}
		if err != nil {
			return "", "", fmt.Errorf("creating container %s: %w", spec.Name, err)
		}
		c = inspected{ID: createdID}
		targetID = cmp.Or(createdID, spec.Name)
		break
	}
	if !c.State.Running {
		if ctx.Err() != nil {
			return "", "", ctx.Err() // not asked to start it
		}
		err := e.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(targetID)+"/start", nil, nil, nil)
		if err != nil {
			if !answered(err) {
				return "", "", fmt.Errorf("starting container %s: %w: %w", spec.Name, ErrStartUnconfirmed, err)
			}
			return "", "", fmt.Errorf("starting container %s: %w", spec.Name, err)
		}
	}
	// Always reinspect the started container by verified ID (including in host
	// network mode) to confirm ownership, spec fingerprint, running state, and
	// actual published address.
	insp, err := e.inspect(ctx, targetID)
	if err != nil {
		return "", "", err
	}
	if !isBarnContainer(insp, wantService) {
		return "", "", fmt.Errorf("container %s wasn't created by Barn; refusing to use it", spec.Name)
	}
	if !matchesSpec(insp) {
		return "", "", fmt.Errorf("container %s no longer matches the requested spec", spec.Name)
	}
	if !insp.State.Running {
		return insp.ID, "", fmt.Errorf("container %s exited immediately after start: %w", spec.Name, ErrNotRunning)
	}
	addr, ok := hostAddr(insp, spec.Port)
	if !ok || addr == "" {
		return insp.ID, "", fmt.Errorf("container %s doesn't publish port %d", spec.Name, spec.Port)
	}
	if spec.NetworkMode == "host" && spec.Host != "" && spec.HostPort != 0 {
		wantAddr := net.JoinHostPort(spec.Host, strconv.Itoa(spec.HostPort))
		if addr != wantAddr {
			return insp.ID, "", fmt.Errorf("container %s maps port %d to %s, want %s", spec.Name, spec.Port, addr, wantAddr)
		}
	}
	return insp.ID, addr, nil
}

func (e *Docker) create(ctx context.Context, spec Spec) (string, error) {
	host := map[string]any{}
	labels := map[string]string{
		imageLabel: spec.Image,
		specLabel:  specFingerprint(spec),
	}
	for k, v := range spec.Labels {
		labels[k] = v
	}
	body := map[string]any{
		"Image":      spec.Image,
		"Env":        spec.Env,
		"Labels":     labels,
		"HostConfig": host,
	}
	if spec.NetworkMode == "host" {
		host["NetworkMode"] = "host"
		bindHost := spec.Host
		if bindHost == "" {
			bindHost = "127.0.0.1"
		}
		if spec.HostPort != 0 {
			labels[portLabelPrefix+strconv.Itoa(spec.Port)] = net.JoinHostPort(bindHost, strconv.Itoa(spec.HostPort))
		}
		if spec.HostWebPort != 0 && len(spec.ExtraPorts) > 0 {
			labels[portLabelPrefix+strconv.Itoa(spec.ExtraPorts[0])] = net.JoinHostPort(bindHost, strconv.Itoa(spec.HostWebPort))
		}
	} else {
		// Loopback only, on ports the engine picks: Barn owns the Service's
		// real port and forwards to this one.
		bindings, exposed := map[string]any{}, map[string]any{}
		for _, p := range append([]int{spec.Port}, spec.ExtraPorts...) {
			port := strconv.Itoa(p) + "/tcp"
			bindings[port] = []map[string]string{{"HostIp": "127.0.0.1", "HostPort": ""}}
			exposed[port] = map[string]any{}
		}
		host["PortBindings"] = bindings
		body["ExposedPorts"] = exposed
	}
	if spec.Volume != "" {
		host["Mounts"] = []map[string]string{{"Type": "volume", "Source": spec.Volume, "Target": spec.VolumeTarget}}
	}
	if len(spec.Cmd) > 0 {
		body["Cmd"] = spec.Cmd
	}
	var created struct {
		Id string `json:"Id"`
	}
	err := e.do(ctx, http.MethodPost, "/containers/create", url.Values{"name": {spec.Name}}, body, &created)
	return created.Id, err
}

func (e *Docker) stopByID(ctx context.Context, id string) error {
	err := e.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/stop",
		url.Values{"t": {strconv.Itoa(int(StopTimeout.Seconds()))}}, nil, nil)
	if isStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

func (e *Docker) Stop(ctx context.Context, name string) error {
	return e.StopVerified(ctx, name, "", "")
}

func (e *Docker) StopVerified(ctx context.Context, name, expectedID, expectedService string) error {
	target := name
	c, err := e.inspect(ctx, name)
	if isStatus(err, http.StatusNotFound) {
		if expectedID == "" {
			return nil
		}
		c, err = e.inspect(ctx, expectedID)
		if isStatus(err, http.StatusNotFound) {
			return nil
		}
		target = expectedID
	}
	if err != nil {
		return err
	}
	if !isBarnContainer(c, expectedService) {
		return fmt.Errorf("container %s wasn't created by Barn; refusing to stop it", target)
	}
	if expectedID != "" && c.ID != "" && c.ID != expectedID {
		// Container at name was replaced by another container; check whether
		// our original verified container ID still exists and stop it instead
		// if so, without silently stopping an unrelated replacement.
		orig, oerr := e.inspect(ctx, expectedID)
		if oerr == nil && isBarnContainer(orig, expectedService) {
			return e.stopByID(ctx, orig.ID)
		}
		if oerr != nil && !isStatus(oerr, http.StatusNotFound) {
			return oerr
		}
		// Original container is gone; stop the current Barn-owned container
		// for the same Service.
	}
	// Always send POST /stop for an existing Barn container even when inspect
	// reports Running=false: engines treat stopping a stopped container as
	// 304 Not Modified (no-op), while an accepted in-flight /start is
	// serialized and stopped rather than escaping cleanup.
	return e.stopByID(ctx, cmp.Or(c.ID, target))
}

// Remove deletes the named container, stopping it first, and its named
// volume (if any). Barn itself never removes Services; tests clean up with
// it.
func (e *Docker) Remove(ctx context.Context, name, volume string) error {
	err := e.do(ctx, http.MethodDelete, "/containers/"+url.PathEscape(name), url.Values{"force": {"1"}, "v": {"1"}}, nil, nil)
	if err != nil && !isStatus(err, http.StatusNotFound) {
		return err
	}
	if volume == "" {
		return nil
	}
	err = e.do(ctx, http.MethodDelete, "/volumes/"+url.PathEscape(volume), url.Values{"force": {"1"}}, nil, nil)
	if isStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

// Exec creates an exec instance in the container, starts it attached and
// reads its output, then asks the engine how it exited. Without a TTY the
// engine sends stdout and stderr multiplexed on one stream (demux).
func (e *Docker) Exec(ctx context.Context, name string, cmd []string) (Output, error) {
	return e.ExecVerified(ctx, name, "", "", cmd)
}

// ExecVerified verifies Barn container ownership, expected Service identity,
// and (when provided) exact container ID before binding exec creation to the
// verified container ID.
func (e *Docker) ExecVerified(ctx context.Context, name, expectedID, expectedService string, cmd []string) (Output, error) {
	if len(cmd) == 0 {
		return Output{}, fmt.Errorf("running empty command in container %s", name)
	}
	c, err := e.inspect(ctx, name)
	if err != nil {
		if isStatus(err, http.StatusNotFound) {
			return Output{}, fmt.Errorf("running %s in container %s: %w", cmd[0], name, errors.Join(ErrNotRunning, err))
		}
		return Output{}, fmt.Errorf("running %s in container %s: %w", cmd[0], name, err)
	}
	if !isBarnContainer(c, expectedService) {
		return Output{}, fmt.Errorf("container %s wasn't created by Barn; refusing to run %s in it", name, cmd[0])
	}
	if expectedID != "" && c.ID != "" && c.ID != expectedID {
		return Output{}, fmt.Errorf("container %s identity changed before running %s: %w", name, cmd[0], ErrNotRunning)
	}
	if !c.State.Running {
		return Output{}, fmt.Errorf("running %s in container %s: %w", cmd[0], name, ErrNotRunning)
	}
	targetID := cmp.Or(c.ID, name)
	var created struct{ Id string }
	err = e.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(targetID)+"/exec", nil,
		map[string]any{"Cmd": cmd, "AttachStdout": true, "AttachStderr": true}, &created)
	if err != nil {
		if isStatus(err, http.StatusNotFound) || isStatus(err, http.StatusConflict) {
			return Output{}, fmt.Errorf("running %s in container %s: %w", cmd[0], name, errors.Join(ErrNotRunning, err))
		}
		return Output{}, fmt.Errorf("running %s in container %s: %w", cmd[0], name, err)
	}
	body, err := json.Marshal(map[string]any{"Detach": false, "Tty": false})
	if err != nil {
		return Output{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://engine/"+APIVersion+"/exec/"+url.PathEscape(created.Id)+"/start", bytes.NewReader(body))
	if err != nil {
		return Output{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.client().Do(req)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return Output{}, err
		}
		return Output{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		ae := &apiError{status: resp.StatusCode, message: strings.TrimSpace(string(data))}
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusConflict {
			return Output{}, fmt.Errorf("running %s in container %s: %w", cmd[0], name, errors.Join(ErrNotRunning, ae))
		}
		return Output{}, fmt.Errorf("running %s in container %s: %w", cmd[0], name, ae)
	}
	var out Output
	if err := demux(resp.Body, &out); err != nil {
		return Output{}, fmt.Errorf("reading the output of %s in container %s: %w", cmd[0], name, err)
	}
	// The stream ends when the command exits, but the engine may record
	// its exit code a moment later.
	delay := 2 * time.Millisecond
	for {
		var inspected struct {
			Running  bool
			ExitCode int
		}
		if err := e.do(ctx, http.MethodGet, "/exec/"+url.PathEscape(created.Id)+"/json", nil, nil, &inspected); err != nil {
			return Output{}, err
		}
		if !inspected.Running {
			out.ExitCode = inspected.ExitCode
			return out, nil
		}
		select {
		case <-ctx.Done():
			return Output{}, ctx.Err()
		case <-time.After(delay):
			if delay < 10*time.Millisecond {
				delay = min(delay*2, 10*time.Millisecond)
			}
		}
	}
}

// demux splits the engine's multiplexed stream into out's Stdout and
// Stderr: frames of an 8-byte header (stream, three zero bytes, big-endian
// length) and that many bytes. Payloads are streamed incrementally instead
// of pre-allocating the advertised header length, so malformed or truncated
// frames cannot trigger huge allocations.
func demux(r io.Reader, out *Output) error {
	br := bufio.NewReader(r)
	var stdout, stderr bytes.Buffer
	var head [8]byte
	for {
		if _, err := io.ReadFull(br, head[:]); err != nil {
			if err == io.EOF {
				out.Stdout = stdout.Bytes()
				out.Stderr = stderr.Bytes()
				return nil
			}
			return err
		}
		n := int64(binary.BigEndian.Uint32(head[4:]))
		var dst io.Writer
		switch head[0] {
		case 1:
			dst = &stdout
		case 2:
			dst = &stderr
		default:
			dst = io.Discard
		}
		if _, err := io.CopyN(dst, br, n); err != nil {
			if errors.Is(err, io.EOF) {
				return io.ErrUnexpectedEOF
			}
			return err
		}
	}
}
