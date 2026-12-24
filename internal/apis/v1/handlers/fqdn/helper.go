package fqdn

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	ostime "time"

	dephttp "github.com/bigstack-oss/bigstack-dependency-go/pkg/http"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/bodies"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/queries"
	"github.com/bigstack-oss/cube-cos-api/internal/cubecos"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/base"
	deffqdn "github.com/bigstack-oss/cube-cos-api/internal/definition/v1/fqdn"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/nodes"
	"github.com/gin-gonic/gin"
	"github.com/go-resty/resty/v2"
	log "go-micro.dev/v5/logger"
)

// ops wraps hex_sdk and the node list; replaced in tests
var ops = struct {
	getNode       func() (*deffqdn.Node, error)
	getFqdn       func() (string, error)
	verifyCert    func(name string) error
	installCert   func(dir string) (*deffqdn.Certificate, error)
	syncCert      func() error
	reloadCert    func() error
	setTuning     func(name string) error
	applyCluster  func(certOnly bool) (string, error)
	restartApi    func() error
	listNodes     func() []nodes.Node
	sourceNodes   func() (map[string]nodes.Node, error)
	sendToPeer    func(node nodes.Node, method, url string, body any) ([]byte, error)
	isControlRole func(role string) bool
	loadSwitch    func() (*deffqdn.Switch, error)
	saveSwitch    func(sw deffqdn.Switch) error
}{
	getNode:       cubecos.GetFqdnNode,
	getFqdn:       cubecos.GetFqdn,
	verifyCert:    cubecos.VerifyFqdnCertificate,
	installCert:   cubecos.InstallFqdnCertificate,
	syncCert:      cubecos.SyncFqdnCertificate,
	reloadCert:    cubecos.ReloadFqdnCertificate,
	setTuning:     cubecos.SetFqdnTuning,
	applyCluster:  cubecos.ApplyFqdnCluster,
	restartApi:    cubecos.RestartApiSoon,
	listNodes:     nodes.List,
	sourceNodes:   cubecos.GetSourceNodeMap,
	sendToPeer:    sendToPeer,
	isControlRole: isControlRole,
	loadSwitch:    cubecos.LoadFqdnSwitch,
	saveSwitch:    cubecos.SaveFqdnSwitch,
}

// one FQDN change at a time on this node
var fqdnMu sync.Mutex

var errBusy = errors.New("another FQDN change is in progress on this node")

// peerHttp calls peers with no retries: a node's commit can take minutes, and repeating it
// would only restart its services again
var peerHttp = newPeerHttp()

func newPeerHttp() *dephttp.Helper {
	h, _ := dephttp.NewHelper(dephttp.Timeout(30*ostime.Minute), dephttp.RetryCount(0))
	return h
}

type httpErr struct {
	code int
	err  error
}

func (e *httpErr) Error() string {
	return e.err.Error()
}

func badRequest(format string, a ...any) error {
	return &httpErr{code: http.StatusBadRequest, err: fmt.Errorf(format, a...)}
}

func conflict(format string, a ...any) error {
	return &httpErr{code: http.StatusConflict, err: fmt.Errorf(format, a...)}
}

// setErr answers err in the shape bodies uses, with data -- the step log of a switch that
// stopped part way -- when there is any: the operator needs to see how far it got
func setErr(c *gin.Context, err error, data any) {
	code := http.StatusInternalServerError
	var he *httpErr
	switch {
	case errors.Is(err, errBusy):
		code = http.StatusConflict
	case errors.As(err, &he):
		code = he.code
	}

	resp := gin.H{
		bodies.Code:   code,
		bodies.Status: strings.ToLower(http.StatusText(code)),
		bodies.Msg:    err.Error(),
	}
	if data != nil {
		resp[bodies.Data] = data
	}
	c.JSON(code, resp)
}

// isForwarded is true for a request another control sent to this node. Only the /fqdn/node
// endpoints check it, and they are node-only, so the router has already checked the node token.
func isForwarded(c *gin.Context) bool {
	return c.GetHeader(nodes.ForwardedHeader) != ""
}

func requireForwarded(c *gin.Context) error {
	if !isForwarded(c) {
		return &httpErr{code: http.StatusForbidden, err: errors.New("only a control node calls this, for another node")}
	}

	return nil
}

func isControlRole(role string) bool {
	return slices.Contains(
		[]string{nodes.RoleControl, nodes.RoleControlConverged, nodes.RoleEdgeCore, nodes.RoleModerator},
		role,
	)
}

func requireControl() error {
	if !ops.isControlRole(base.CurrentRole) {
		return badRequest("run this on a control node, not on a %s node", base.CurrentRole)
	}

	return nil
}

// unlistedNodes are the cluster's nodes the node list does not have. The list stays empty until
// its first sync, over a minute after cube-cos-api starts (a set or reset restarts it), and
// walking it then would skip every other node without a word.
func unlistedNodes() ([]nodes.Node, error) {
	source, err := ops.sourceNodes()
	if err != nil {
		return nil, fmt.Errorf("cannot read the cluster's nodes: %v", err)
	}

	delete(source, base.Hostname)
	for _, n := range ops.listNodes() {
		delete(source, n.Hostname)
	}

	return slices.SortedFunc(maps.Values(source), func(a, b nodes.Node) int {
		return strings.Compare(a.Hostname, b.Hostname)
	}), nil
}

// requireEveryNode refuses while the node list lacks a node that has to take the change
func requireEveryNode() error {
	missing, err := unlistedNodes()
	if err != nil {
		return err
	}
	if len(missing) == 0 {
		return nil
	}

	names := []string{}
	for _, n := range missing {
		names = append(names, n.Hostname)
	}

	return conflict("cube-cos-api started a moment ago and has not seen %s yet; nothing was changed, run the command again in two minutes",
		strings.Join(names, ", "))
}

// peers are every other node, controls first: they serve the web UIs, so they move before
// the computes, whose only part is the console URL
func peers() []nodes.Node {
	controls, others := []nodes.Node{}, []nodes.Node{}
	seen := map[string]bool{base.Hostname: true}
	for _, n := range ops.listNodes() {
		if n.IsLocal() || seen[n.Hostname] {
			continue
		}
		seen[n.Hostname] = true

		if ops.isControlRole(n.Role) {
			controls = append(controls, n)
		} else {
			others = append(others, n)
		}
	}

	return append(controls, others...)
}

func peerControls() []nodes.Node {
	controls := []nodes.Node{}
	for _, n := range peers() {
		if ops.isControlRole(n.Role) {
			controls = append(controls, n)
		}
	}

	return controls
}

func sendToPeer(node nodes.Node, method, url string, body any) ([]byte, error) {
	req := peerHttp.R().SetHeaders(nodes.GetForwardedHeaders())
	if body != nil {
		req.SetHeader("Content-Type", "application/json").SetBody(body)
	}

	resp, err := req.Execute(method, url)
	if err != nil {
		return nil, err
	}
	if resp.IsError() {
		return nil, errors.New(respMsg(resp))
	}

	return resp.Body(), nil
}

func respMsg(resp *resty.Response) string {
	msg := struct {
		Msg string `json:"msg"`
	}{}
	err := json.Unmarshal(resp.Body(), &msg)
	if err == nil && msg.Msg != "" {
		return msg.Msg
	}

	return fmt.Sprintf("%s %s", resp.Status(), strings.TrimSpace(resp.String()))
}

func reqId(c *gin.Context) string {
	return queries.GetReqId(c)
}

func getFqdn(c *gin.Context) {
	status, err := collectStatus()
	if err != nil {
		log.Errorf("fqdn(%s): %v", reqId(c), err)
		setErr(c, err, nil)
		return
	}

	bodies.SetOk(c, "fetch fqdn successfully", status)
}

// collectStatus is this node's view, with every other node's
func collectStatus() (*deffqdn.Status, error) {
	local, err := ops.getNode()
	if err != nil {
		return nil, err
	}

	status := &deffqdn.Status{
		Fqdn:        local.Fqdn,
		PublicHost:  local.PublicHost,
		Certificate: local.Certificate,
		Nodes:       []deffqdn.Node{*local},
	}

	for _, n := range peers() {
		status.Nodes = append(status.Nodes, peerStatus(n))
	}

	missing, err := unlistedNodes()
	if err != nil {
		return nil, err
	}
	for _, n := range missing {
		status.Nodes = append(status.Nodes, deffqdn.Node{
			Hostname: n.Hostname,
			Role:     n.Role,
			Error:    "not seen by cube-cos-api since it started",
		})
	}

	status.LastSwitch = lastSwitch()
	return status, nil
}

// lastSwitch is the cluster's last switch, nil when it cannot be read. One this node left
// running while nothing holds fqdnMu here was cut short with the API that ran it, so it is
// recorded as failed; it is read again under the lock, as it may have just ended.
func lastSwitch() *deffqdn.Switch {
	sw, err := ops.loadSwitch()
	if err != nil {
		log.Errorf("fqdn: reading the last switch: %v", err)
		return nil
	}
	if !isOwnRunningSwitch(sw) || !fqdnMu.TryLock() {
		return sw
	}
	defer fqdnMu.Unlock()

	sw, err = ops.loadSwitch()
	if err != nil {
		log.Errorf("fqdn: reading the last switch: %v", err)
		return nil
	}
	if !isOwnRunningSwitch(sw) {
		return sw
	}

	sw.State = deffqdn.SwitchFailed
	sw.Message = fmt.Sprintf("cube-cos-api on %s stopped before the switch finished; run the command again to finish", base.Hostname)
	sw.FinishedAt = now()
	saveSwitch(*sw)
	return sw
}

func isOwnRunningSwitch(sw *deffqdn.Switch) bool {
	return sw != nil && sw.State == deffqdn.SwitchRunning && sw.Node == base.Hostname
}

// startSwitch records a switch to name as running; called under fqdnMu, once the checks passed
func startSwitch(c *gin.Context, name string) *deffqdn.Switch {
	sw := &deffqdn.Switch{
		Id:        reqId(c),
		Fqdn:      name,
		Node:      base.Hostname,
		State:     deffqdn.SwitchRunning,
		StartedAt: now(),
	}
	if sw.Id == "" {
		sw.Id = strconv.FormatInt(ostime.Now().UnixNano(), 36)
	}

	saveSwitch(*sw)
	return sw
}

// endSwitch records how the switch ended: failed with err, or succeeded
func endSwitch(sw *deffqdn.Switch, out string, err error) {
	sw.State, sw.Message = deffqdn.SwitchSucceeded, ""
	if err != nil {
		sw.State, sw.Message = deffqdn.SwitchFailed, err.Error()
	}
	sw.Output = out
	sw.FinishedAt = now()
	saveSwitch(*sw)
}

// saveSwitch only logs a failure: the switch does not depend on its record
func saveSwitch(sw deffqdn.Switch) {
	err := ops.saveSwitch(sw)
	if err != nil {
		log.Errorf("fqdn(%s): recording the switch as %s: %v", sw.Id, sw.State, err)
	}
}

func now() string {
	return ostime.Now().UTC().Format(ostime.RFC3339)
}

func peerStatus(n nodes.Node) deffqdn.Node {
	failed := deffqdn.Node{Hostname: n.Hostname, Role: n.Role}
	if n.IsDown() {
		failed.Error = "down"
		return failed
	}

	b, err := ops.sendToPeer(n, http.MethodGet, n.FqdnNodeUrl(), nil)
	if err != nil {
		failed.Error = err.Error()
		return failed
	}

	resp := struct {
		Data deffqdn.Node `json:"data"`
	}{}
	err = json.Unmarshal(b, &resp)
	if err != nil {
		failed.Error = fmt.Sprintf("unexpected answer: %v", err)
		return failed
	}

	return resp.Data
}

func setFqdn(c *gin.Context) {
	req := deffqdn.SetReq{}
	err := c.ShouldBindJSON(&req)
	if err != nil {
		setErr(c, badRequest("the request body is not valid: %v", err), nil)
		return
	}

	name := deffqdn.Normalize(req.Fqdn)
	if name == "" {
		setErr(c, badRequest("no FQDN given; reset it to serve the web UIs on the control VIP"), nil)
		return
	}

	switchFqdn(c, name)
}

func resetFqdn(c *gin.Context) {
	switchFqdn(c, "")
}

// switchFqdn moves the web UIs onto name, or back to the control VIP for ""
func switchFqdn(c *gin.Context, name string) {
	out, err := doSwitch(c, name)
	result := deffqdn.Result{Fqdn: name, Output: out}
	if err != nil {
		log.Errorf("fqdn(%s): switching to %q: %v", reqId(c), name, err)
		setErr(c, err, result)
		return
	}

	msg := fmt.Sprintf("the web UIs are served on %s", name)
	if name == "" {
		msg = "the FQDN is reset; the web UIs are served on the control VIP"
	}
	bodies.SetOk(c, msg, result)
}

func doSwitch(c *gin.Context, name string) (string, error) {
	err := requireControl()
	if err != nil {
		return "", err
	}

	if name != "" && !deffqdn.IsValid(name) {
		return "", badRequest("%s is not a valid FQDN", name)
	}

	if !fqdnMu.TryLock() {
		return "", errBusy
	}
	defer fqdnMu.Unlock()

	if name != "" {
		err = ops.verifyCert(name)
		if err != nil {
			return "", badRequest("%v", err)
		}
	}

	// every node carries the FQDN, so refuse while one cannot be reached rather than leave
	// the cluster half switched
	err = requireEveryNode()
	if err != nil {
		return "", err
	}
	targets := peers()
	for _, n := range targets {
		// a syncing node has not answered cube-cos-api yet, so it may not take the change either
		if !n.IsUp() {
			return "", conflict("node %s is %s; every node takes the FQDN, nothing was changed", n.Hostname, n.Status)
		}
	}

	sw := startSwitch(c, name)
	out, err := runSwitch(c, name, targets, sw)
	if err != nil {
		endSwitch(sw, out, err)
	}

	return out, err
}

// runSwitch moves this node, then every other node, then the cluster, and restarts the API
// everywhere. It records the switch as done before the restarts: this node's own ends the
// process, and the caller's request with it.
func runSwitch(c *gin.Context, name string, targets []nodes.Node, sw *deffqdn.Switch) (string, error) {
	steps := []string{}
	// a control that joined after the certificate was installed has none, and a node serves
	// the certificate only when it has it at commit time
	if name != "" {
		err := ops.syncCert()
		if err != nil {
			return "", fmt.Errorf("copying the certificate to every control: %v; nothing else was changed", err)
		}
		steps = append(steps, "fqdn: the certificate is on every control")
	}

	err := ops.setTuning(name)
	if err != nil {
		return "", fmt.Errorf("%s: %v; nothing else was changed", base.Hostname, err)
	}
	steps = append(steps, fmt.Sprintf("fqdn: %s committed", base.Hostname))

	for _, n := range targets {
		_, err = ops.sendToPeer(n, http.MethodPut, n.FqdnNodeUrl(), deffqdn.SetReq{Fqdn: name})
		if err != nil {
			return strings.Join(steps, "\n"), fmt.Errorf(
				"%s: %v; the nodes before it are switched, run the command again to finish", n.Hostname, err)
		}
		steps = append(steps, fmt.Sprintf("fqdn: %s committed", n.Hostname))
	}

	out, err := ops.applyCluster(false)
	steps = append(steps, out)
	if err != nil {
		return strings.Join(steps, "\n"), fmt.Errorf("%v; every node is switched, run the command again to finish", err)
	}

	// the public host, the SAML SP and the links are read when the API starts
	steps = append(steps, "fqdn: cube-cos-api restarts on every node")
	endSwitch(sw, strings.Join(steps, "\n"), nil)
	failed := restartApis(c, targets)
	if len(failed) > 0 {
		steps[len(steps)-1] = fmt.Sprintf(
			"fqdn: cube-cos-api restarts on every node but %s; run systemctl restart cube-cos-api there",
			strings.Join(failed, ", "))
		endSwitch(sw, strings.Join(steps, "\n"), nil)
	}

	return strings.Join(steps, "\n"), nil
}

// restartApis returns the nodes whose cube-cos-api could not be told to restart
func restartApis(c *gin.Context, targets []nodes.Node) []string {
	failed := []string{}
	for _, n := range targets {
		_, err := ops.sendToPeer(n, http.MethodPut, n.FqdnNodeApiUrl(), nil)
		if err != nil {
			log.Errorf("fqdn(%s): restarting cube-cos-api on %s: %v", reqId(c), n.Hostname, err)
			failed = append(failed, n.Hostname)
		}
	}

	err := ops.restartApi()
	if err != nil {
		log.Errorf("fqdn(%s): restarting cube-cos-api here: %v", reqId(c), err)
		failed = append(failed, base.Hostname)
	}

	return failed
}

func installCertificate(c *gin.Context) {
	cert, out, err := doInstall(c)
	if err != nil {
		log.Errorf("fqdn(%s): installing the certificate: %v", reqId(c), err)
		setErr(c, err, deffqdn.Result{Output: out})
		return
	}

	bodies.SetOk(c, "the certificate is installed", cert)
}

func doInstall(c *gin.Context) (*deffqdn.Certificate, string, error) {
	err := requireControl()
	if err != nil {
		return nil, "", err
	}

	req := deffqdn.CertificateReq{}
	err = c.ShouldBindJSON(&req)
	if err != nil {
		return nil, "", badRequest("the request body is not valid: %v", err)
	}
	if req.Certificate == "" || req.PrivateKey == "" || req.CaCertificate == "" {
		return nil, "", badRequest("the certificate, its private key and the CA certificate are all required")
	}

	if !fqdnMu.TryLock() {
		return nil, "", errBusy
	}
	defer fqdnMu.Unlock()

	// every control has to reload a replacement
	err = requireEveryNode()
	if err != nil {
		return nil, "", err
	}

	dir, err := writeCertificateSet(req)
	if dir != "" {
		defer os.RemoveAll(dir)
	}
	if err != nil {
		return nil, "", err
	}

	cert, err := ops.installCert(dir)
	if err != nil {
		return nil, "", badRequest("%v", err)
	}

	name, err := ops.getFqdn()
	if err != nil || name == "" {
		// nothing serves it until an FQDN is set
		return cert, "", nil
	}

	// a replacement for the FQDN in use goes in front of browsers now
	out := []string{}
	err = ops.reloadCert()
	if err != nil {
		return cert, "", fmt.Errorf("the certificate is installed, but %s did not reload it: %v", base.Hostname, err)
	}
	for _, n := range peerControls() {
		_, err = ops.sendToPeer(n, http.MethodPut, n.FqdnNodeCertificateUrl(), nil)
		if err != nil {
			return cert, strings.Join(out, "\n"), fmt.Errorf("the certificate is installed, but %s did not reload it: %v", n.Hostname, err)
		}
		out = append(out, fmt.Sprintf("fqdn: %s reloaded", n.Hostname))
	}

	clusterOut, err := ops.applyCluster(true)
	out = append(out, clusterOut)
	if err != nil {
		return cert, strings.Join(out, "\n"), err
	}

	return cert, strings.Join(out, "\n"), nil
}

// certStageDir holds the request's PEMs until hex_sdk installs them: tmpfs, so the private
// key never reaches a disk here; replaced in tests
var certStageDir = "/run"

// writeCertificateSet puts the request's PEMs where hex_sdk fqdn_cert_install reads them, in
// a directory only root can read; the caller removes it
func writeCertificateSet(req deffqdn.CertificateReq) (string, error) {
	dir, err := os.MkdirTemp(certStageDir, "cube-fqdn-cert-")
	if err != nil {
		return "", err
	}

	err = os.Chmod(dir, 0700)
	if err != nil {
		return dir, err
	}

	files := map[string]string{
		deffqdn.CertificateFile:   req.Certificate,
		deffqdn.PrivateKeyFile:    req.PrivateKey,
		deffqdn.CaCertificateFile: req.CaCertificate,
	}
	for name, content := range files {
		err = os.WriteFile(filepath.Join(dir, name), []byte(content), 0600)
		if err != nil {
			return dir, err
		}
	}

	return dir, nil
}

func getNode(c *gin.Context) {
	err := requireForwarded(c)
	if err != nil {
		setErr(c, err, nil)
		return
	}

	node, err := ops.getNode()
	if err != nil {
		setErr(c, err, nil)
		return
	}

	bodies.SetOk(c, "fetch fqdn successfully", node)
}

// setNode commits the FQDN a control asked for on this node, "" removing it
func setNode(c *gin.Context) {
	err := requireForwarded(c)
	if err != nil {
		setErr(c, err, nil)
		return
	}

	req := deffqdn.SetReq{}
	err = c.ShouldBindJSON(&req)
	if err != nil {
		setErr(c, badRequest("the request body is not valid: %v", err), nil)
		return
	}

	name := deffqdn.Normalize(req.Fqdn)
	if name != "" && !deffqdn.IsValid(name) {
		setErr(c, badRequest("%s is not a valid FQDN", name), nil)
		return
	}

	if !fqdnMu.TryLock() {
		setErr(c, errBusy, nil)
		return
	}
	defer fqdnMu.Unlock()

	err = ops.setTuning(name)
	if err != nil {
		log.Errorf("fqdn(%s): committing %q here: %v", reqId(c), name, err)
		setErr(c, err, nil)
		return
	}

	bodies.SetOk(c, fmt.Sprintf("%s committed", base.Hostname), nil)
}

func reloadNodeCertificate(c *gin.Context) {
	err := requireForwarded(c)
	if err != nil {
		setErr(c, err, nil)
		return
	}

	err = ops.reloadCert()
	if err != nil {
		setErr(c, err, nil)
		return
	}

	bodies.SetOk(c, fmt.Sprintf("%s reloaded the certificate", base.Hostname), nil)
}

func restartNodeApi(c *gin.Context) {
	err := requireForwarded(c)
	if err != nil {
		setErr(c, err, nil)
		return
	}

	err = ops.restartApi()
	if err != nil {
		setErr(c, err, nil)
		return
	}

	bodies.SetOk(c, fmt.Sprintf("cube-cos-api restarts on %s", base.Hostname), nil)
}
