package fqdn

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/bigstack-oss/cube-cos-api/internal/apis"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/base"
	deffqdn "github.com/bigstack-oss/cube-cos-api/internal/definition/v1/fqdn"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/nodes"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/status"
	"github.com/gin-gonic/gin"
)

type rig struct {
	t        *testing.T
	events   []string
	failOn   map[string]error
	nodes    []nodes.Node
	unlisted []nodes.Node // in the cluster, not in the node list yet
	fqdn     string
	sw       *deffqdn.Switch  // the record in MongoDB
	saved    []deffqdn.Switch // every write of it, in order
	restore  func()
}

func newRig(t *testing.T) *rig {
	r := &rig{t: t, failOn: map[string]error{}}
	saved := ops
	host, role := base.Hostname, base.CurrentRole
	base.Hostname, base.CurrentRole = "cc1", nodes.RoleControl

	ev := func(e string) error {
		r.events = append(r.events, e)
		return r.failOn[e]
	}
	ops.getNode = func() (*deffqdn.Node, error) {
		return &deffqdn.Node{Hostname: "cc1", Fqdn: r.fqdn, PublicHost: "10.1.0.100"}, nil
	}
	ops.getFqdn = func() (string, error) { return r.fqdn, nil }
	ops.verifyCert = func(name string) error { return ev("verify " + name) }
	ops.installCert = func(dir string) (*deffqdn.Certificate, error) {
		return &deffqdn.Certificate{Fingerprint: "AA"}, ev("install")
	}
	ops.syncCert = func() error { return ev("sync cert") }
	ops.reloadCert = func() error { return ev("reload cc1") }
	ops.setTuning = func(name string) error { return ev("tuning cc1 " + name) }
	ops.applyCluster = func(certOnly bool) (string, error) {
		if certOnly {
			return "certs", ev("cluster cert")
		}
		return "cluster", ev("cluster")
	}
	ops.restartApi = func() error { return ev("restart cc1") }
	ops.listNodes = func() []nodes.Node { return r.nodes }
	ops.sourceNodes = func() (map[string]nodes.Node, error) {
		source := map[string]nodes.Node{"cc1": {Hostname: "cc1", Role: nodes.RoleControl}}
		for _, n := range append(slices.Clone(r.nodes), r.unlisted...) {
			source[n.Hostname] = n
		}
		return source, nil
	}
	ops.sendToPeer = func(n nodes.Node, method, url string, body any) ([]byte, error) {
		e := method + " " + n.Hostname + " " + url[strings.Index(url, "/fqdn"):]
		if req, ok := body.(deffqdn.SetReq); ok {
			e += " " + req.Fqdn
		}
		if err := ev(e); err != nil {
			return nil, err
		}
		return []byte(`{"data":{"hostname":"` + n.Hostname + `"}}`), nil
	}
	ops.loadSwitch = func() (*deffqdn.Switch, error) {
		if r.sw == nil {
			return nil, nil
		}
		sw := *r.sw
		return &sw, nil
	}
	ops.saveSwitch = func(sw deffqdn.Switch) error {
		r.sw = &sw
		r.saved = append(r.saved, sw)
		return nil
	}

	stage := certStageDir
	certStageDir = t.TempDir()

	r.restore = func() { ops = saved; base.Hostname, base.CurrentRole = host, role; certStageDir = stage }
	t.Cleanup(r.restore)
	return r
}

func (r *rig) node(name, role, st string) {
	r.nodes = append(r.nodes, nodes.Node{Hostname: name, Role: role, Status: st, Protocol: "http", Address: name + ":8082"})
}

func (r *rig) call(h gin.HandlerFunc, method, body string, forwarded bool) (int, map[string]any) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(method, "/api/v1/datacenters/dc/fqdn", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	if forwarded {
		c.Request.Header.Set(nodes.ForwardedHeader, "cc9")
	}
	h(c)

	resp := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return w.Code, resp
}

// states are the states the switch was written with, in order
func (r *rig) states() string {
	s := []string{}
	for _, sw := range r.saved {
		s = append(s, sw.State)
	}
	return strings.Join(s, ",")
}

func (r *rig) want(events ...string) {
	r.t.Helper()
	if strings.Join(r.events, "|") != strings.Join(events, "|") {
		r.t.Errorf("events:\n got  %q\n want %q", r.events, events)
	}
}

// The router takes the first four from a cluster admin (the COS UI) or a node (the CLI on a
// control node), and the /fqdn/node endpoints from a node only: a control calling its peers.
func TestRouteAccess(t *testing.T) {
	for _, h := range Handlers {
		want := apis.AccessAdmin
		if strings.HasPrefix(h.Path, "/fqdn/node") {
			want = apis.AccessNode
		}
		if h.Access != want {
			t.Errorf("%s %s: access %d, want %d", h.Method, h.Path, h.Access, want)
		}
	}
}

func TestSetFqdnRejectsBadNames(t *testing.T) {
	for _, name := range []string{"10.1.0.100", "nodot", "-a.example.test", "a..test", strings.Repeat("a", 250) + ".test"} {
		r := newRig(t)
		code, _ := r.call(setFqdn, http.MethodPut, `{"fqdn":"`+name+`"}`, false)
		if code != http.StatusBadRequest {
			t.Errorf("%s: code %d, want 400", name, code)
		}
		r.want()
	}
}

func TestSetFqdnRefusedOnCompute(t *testing.T) {
	r := newRig(t)
	base.CurrentRole = nodes.RoleCompute
	code, _ := r.call(setFqdn, http.MethodPut, `{"fqdn":"cos.example.test"}`, false)
	if code != http.StatusBadRequest {
		t.Errorf("code %d, want 400", code)
	}
	r.want()
}

func TestSetFqdnNeedsCertificateCoveringIt(t *testing.T) {
	r := newRig(t)
	r.node("cc2", nodes.RoleControl, status.Up)
	r.failOn["verify cos.example.test"] = errors.New("the certificate does not cover cos.example.test")
	code, resp := r.call(setFqdn, http.MethodPut, `{"fqdn":"Cos.Example.Test "}`, false)
	if code != http.StatusBadRequest || !strings.Contains(resp["msg"].(string), "does not cover") {
		t.Errorf("code %d msg %v, want 400 naming the certificate", code, resp["msg"])
	}
	r.want("verify cos.example.test")
}

// A syncing node has not answered cube-cos-api yet, so it is refused like one that is down.
func TestSetFqdnRefusesWhileANodeIsNotUp(t *testing.T) {
	for _, st := range []string{status.Down, status.Syncing} {
		r := newRig(t)
		r.node("cc2", nodes.RoleControl, status.Up)
		r.node("cp1", nodes.RoleCompute, st)
		code, resp := r.call(setFqdn, http.MethodPut, `{"fqdn":"cos.example.test"}`, false)
		if code != http.StatusConflict || !strings.Contains(resp["msg"].(string), "node cp1 is "+st+"; ") {
			t.Errorf("%s: code %d msg %v, want 409 naming cp1", st, code, resp["msg"])
		}
		r.want("verify cos.example.test")
	}
}

func TestSetFqdnSwitchesEveryNodeThenTheCluster(t *testing.T) {
	r := newRig(t)
	r.node("cp1", nodes.RoleCompute, status.Up)
	r.node("cc2", nodes.RoleControl, status.Up)
	r.node("cc1", nodes.RoleControl, status.Up) // this node, as the node list has it
	r.node("cc3", nodes.RoleControlConverged, status.Up)
	code, resp := r.call(setFqdn, http.MethodPut, `{"fqdn":"cos.example.test"}`, false)
	if code != http.StatusOK {
		t.Fatalf("code %d (%v), want 200", code, resp["msg"])
	}
	r.want(
		"verify cos.example.test",
		"sync cert",
		"tuning cc1 cos.example.test",
		"PUT cc2 /fqdn/node cos.example.test",
		"PUT cc3 /fqdn/node cos.example.test",
		"PUT cp1 /fqdn/node cos.example.test",
		"cluster",
		"PUT cc2 /fqdn/node/api",
		"PUT cc3 /fqdn/node/api",
		"PUT cp1 /fqdn/node/api",
		"restart cc1",
	)
}

// The last step says every node restarts only when every node was told to.
func TestSetFqdnNamesTheNodesWhoseApiWasNotRestarted(t *testing.T) {
	for _, tt := range []struct {
		failOn []string
		last   string
	}{
		{nil, "fqdn: cube-cos-api restarts on every node"},
		{[]string{"PUT cc2 /fqdn/node/api", "restart cc1"},
			"fqdn: cube-cos-api restarts on every node but cc2, cc1; run systemctl restart cube-cos-api there"},
	} {
		r := newRig(t)
		r.node("cc2", nodes.RoleControl, status.Up)
		r.node("cp1", nodes.RoleCompute, status.Up)
		for _, e := range tt.failOn {
			r.failOn[e] = errors.New("connection refused")
		}
		code, resp := r.call(setFqdn, http.MethodPut, `{"fqdn":"cos.example.test"}`, false)
		data, _ := resp["data"].(map[string]any)
		if code != http.StatusOK || data == nil || !strings.HasSuffix(data["output"].(string), "\n"+tt.last) {
			t.Errorf("failing %v: code %d data %v, want 200 ending with %q", tt.failOn, code, resp["data"], tt.last)
		}
	}
}

func TestSetFqdnStopsAtTheFirstNodeThatFails(t *testing.T) {
	r := newRig(t)
	r.node("cc2", nodes.RoleControl, status.Up)
	r.node("cc3", nodes.RoleControl, status.Up)
	r.failOn["PUT cc2 /fqdn/node cos.example.test"] = errors.New("commit failed")
	code, resp := r.call(setFqdn, http.MethodPut, `{"fqdn":"cos.example.test"}`, false)
	if code != http.StatusInternalServerError || !strings.Contains(resp["msg"].(string), "run the command again") {
		t.Errorf("code %d msg %v, want 500 asking for a re-run", code, resp["msg"])
	}
	r.want("verify cos.example.test", "sync cert", "tuning cc1 cos.example.test", "PUT cc2 /fqdn/node cos.example.test")
}

// A control that joined after the certificate was installed gets it before any node commits,
// so a node never commits the FQDN without the certificate to serve on it.
func TestSetFqdnStopsWhenTheCertificateCannotBeCopied(t *testing.T) {
	r := newRig(t)
	r.node("cc2", nodes.RoleControl, status.Up)
	r.failOn["sync cert"] = errors.New("the certificate is installed here but could not be copied to every control node")
	code, resp := r.call(setFqdn, http.MethodPut, `{"fqdn":"cos.example.test"}`, false)
	if code != http.StatusInternalServerError || !strings.Contains(resp["msg"].(string), "nothing else was changed") {
		t.Errorf("code %d msg %v, want 500 saying nothing else was changed", code, resp["msg"])
	}
	r.want("verify cos.example.test", "sync cert")
}

func TestSetFqdnReportsTheClusterPart(t *testing.T) {
	r := newRig(t)
	r.failOn["cluster"] = errors.New("the cluster-wide part failed: rancher")
	code, resp := r.call(setFqdn, http.MethodPut, `{"fqdn":"cos.example.test"}`, false)
	data, _ := resp["data"].(map[string]any)
	if code != http.StatusInternalServerError || data == nil || !strings.Contains(data["output"].(string), "cluster") {
		t.Errorf("code %d data %v, want 500 carrying the step log", code, resp["data"])
	}
	r.want("verify cos.example.test", "sync cert", "tuning cc1 cos.example.test", "cluster")
}

func TestResetFqdnSkipsTheCertificate(t *testing.T) {
	r := newRig(t)
	r.node("cc2", nodes.RoleControl, status.Up)
	code, _ := r.call(resetFqdn, http.MethodDelete, ``, false)
	if code != http.StatusOK {
		t.Fatalf("code %d, want 200", code)
	}
	r.want("tuning cc1 ", "PUT cc2 /fqdn/node ", "cluster", "PUT cc2 /fqdn/node/api", "restart cc1")
}

func TestInstallCertificateNeedsAllThree(t *testing.T) {
	r := newRig(t)
	code, _ := r.call(installCertificate, http.MethodPut, `{"certificate":"c","privateKey":"k"}`, false)
	if code != http.StatusBadRequest {
		t.Errorf("code %d, want 400", code)
	}
	r.want()
}

func TestInstallCertificateWithoutFqdnServesNothingYet(t *testing.T) {
	r := newRig(t)
	r.node("cc2", nodes.RoleControl, status.Up)
	code, resp := r.call(installCertificate, http.MethodPut, `{"certificate":"c","privateKey":"k","caCertificate":"a"}`, false)
	if code != http.StatusOK {
		t.Fatalf("code %d (%v), want 200", code, resp["msg"])
	}
	r.want("install")
}

func TestInstallCertificateReplacesTheOneInUse(t *testing.T) {
	r := newRig(t)
	r.fqdn = "cos.example.test"
	r.node("cc2", nodes.RoleControl, status.Up)
	r.node("cp1", nodes.RoleCompute, status.Up)
	code, resp := r.call(installCertificate, http.MethodPut, `{"certificate":"c","privateKey":"k","caCertificate":"a"}`, false)
	if code != http.StatusOK {
		t.Fatalf("code %d (%v), want 200", code, resp["msg"])
	}
	r.want("install", "reload cc1", "PUT cc2 /fqdn/node/certificate", "cluster cert")
}

func TestInstallCertificateRejectsWhatTheSdkRejects(t *testing.T) {
	r := newRig(t)
	r.failOn["install"] = errors.New("the private key does not belong to the certificate")
	code, resp := r.call(installCertificate, http.MethodPut, `{"certificate":"c","privateKey":"k","caCertificate":"a"}`, false)
	if code != http.StatusBadRequest || !strings.Contains(resp["msg"].(string), "private key") {
		t.Errorf("code %d msg %v, want 400 with the reason", code, resp["msg"])
	}
}

func TestNodeEndpointsNeedAForwardedRequest(t *testing.T) {
	for name, h := range map[string]gin.HandlerFunc{
		"get": getNode, "set": setNode, "reload": reloadNodeCertificate, "restart": restartNodeApi,
	} {
		r := newRig(t)
		code, _ := r.call(h, http.MethodPut, `{"fqdn":"cos.example.test"}`, false)
		if code != http.StatusForbidden {
			t.Errorf("%s: code %d, want 403", name, code)
		}
		r.want()
	}
}

func TestSetNodeCommitsHere(t *testing.T) {
	r := newRig(t)
	code, _ := r.call(setNode, http.MethodPut, `{"fqdn":"cos.example.test"}`, true)
	if code != http.StatusOK {
		t.Errorf("code %d, want 200", code)
	}
	r.want("tuning cc1 cos.example.test")
}

// Right after cube-cos-api starts its node list is empty. A change must not walk that list and
// report success for this node alone.
func TestChangesRefusedWhileTheNodeListIsIncomplete(t *testing.T) {
	cert := `{"certificate":"c","privateKey":"k","caCertificate":"a"}`
	for _, tt := range []struct {
		name, method, body, before string
		handler                    gin.HandlerFunc
	}{
		{"set", http.MethodPut, `{"fqdn":"cos.example.test"}`, "verify cos.example.test", setFqdn},
		{"reset", http.MethodDelete, ``, "", resetFqdn},
		{"certificate", http.MethodPut, cert, "", installCertificate},
	} {
		r := newRig(t)
		r.fqdn = "cos.example.test"
		r.node("cc2", nodes.RoleControl, status.Up)
		r.unlisted = []nodes.Node{{Hostname: "cp1", Role: nodes.RoleCompute}, {Hostname: "cc3", Role: nodes.RoleControl}}
		code, resp := r.call(tt.handler, tt.method, tt.body, false)
		if code != http.StatusConflict || !strings.Contains(resp["msg"].(string), "has not seen cc3, cp1 yet; nothing was changed") {
			t.Errorf("%s: code %d msg %v, want 409 naming the nodes", tt.name, code, resp["msg"])
		}
		if tt.before == "" {
			r.want()
		} else {
			r.want(tt.before)
		}
	}
}

func TestGetFqdnNamesTheNodesItCannotSeeYet(t *testing.T) {
	r := newRig(t)
	r.unlisted = []nodes.Node{{Hostname: "cc2", Role: nodes.RoleControl}}
	code, resp := r.call(getFqdn, http.MethodGet, ``, false)
	if code != http.StatusOK {
		t.Fatalf("code %d (%v), want 200", code, resp["msg"])
	}
	list := resp["data"].(map[string]any)["nodes"].([]any)
	if len(list) != 2 || list[1].(map[string]any)["hostname"] != "cc2" || list[1].(map[string]any)["error"] == nil {
		t.Errorf("nodes %v, want cc1 and cc2 with an error", list)
	}
}

// A switch is recorded once its checks passed, and recorded as succeeded before the API
// restarts: this node's own restart ends the request, and the caller learns the outcome from
// GET /fqdn.
func TestSetFqdnRecordsTheSwitchBeforeTheRestart(t *testing.T) {
	r := newRig(t)
	r.node("cc2", nodes.RoleControl, status.Up)
	atRestart := ""
	restart := ops.restartApi
	ops.restartApi = func() error {
		atRestart = r.sw.State
		return restart()
	}

	code, resp := r.call(setFqdn, http.MethodPut, `{"fqdn":"cos.example.test"}`, false)
	if code != http.StatusOK {
		t.Fatalf("code %d (%v), want 200", code, resp["msg"])
	}
	if r.states() != "running,succeeded" || atRestart != deffqdn.SwitchSucceeded {
		t.Errorf("states %q, %q at the restart; want running,succeeded and succeeded", r.states(), atRestart)
	}
	sw := r.sw
	if sw.Fqdn != "cos.example.test" || sw.Node != "cc1" || sw.Id == "" || sw.Message != "" ||
		sw.StartedAt == "" || sw.FinishedAt == "" ||
		!strings.HasSuffix(sw.Output, "\nfqdn: cube-cos-api restarts on every node") {
		t.Errorf("switch %+v", *sw)
	}
}

// The APIs that could not be told to restart are written over the optimistic last line.
func TestSetFqdnRecordsTheApisItCouldNotRestart(t *testing.T) {
	r := newRig(t)
	r.node("cc2", nodes.RoleControl, status.Up)
	r.failOn["PUT cc2 /fqdn/node/api"] = errors.New("connection refused")
	r.call(setFqdn, http.MethodPut, `{"fqdn":"cos.example.test"}`, false)
	if r.states() != "running,succeeded,succeeded" ||
		!strings.HasSuffix(r.sw.Output, "every node but cc2; run systemctl restart cube-cos-api there") {
		t.Errorf("states %q output %q", r.states(), r.sw.Output)
	}
}

func TestSetFqdnRecordsWhereItFailed(t *testing.T) {
	for _, tt := range []struct {
		failOn, msg, output string
	}{
		{"sync cert", "nothing else was changed", ""},
		{"PUT cc2 /fqdn/node cos.example.test", "cc2: commit failed; the nodes before it are switched", "fqdn: cc1 committed"},
		{"cluster", "every node is switched, run the command again to finish", "fqdn: cc2 committed\ncluster"},
	} {
		r := newRig(t)
		r.node("cc2", nodes.RoleControl, status.Up)
		r.failOn[tt.failOn] = errors.New("commit failed")
		code, _ := r.call(setFqdn, http.MethodPut, `{"fqdn":"cos.example.test"}`, false)
		sw := r.sw
		if code != http.StatusInternalServerError || r.states() != "running,failed" ||
			!strings.Contains(sw.Message, tt.msg) || !strings.HasSuffix(sw.Output, tt.output) || sw.FinishedAt == "" {
			t.Errorf("%s: code %d states %q switch %+v", tt.failOn, code, r.states(), *sw)
		}
	}
}

// A request refused by its checks changes nothing, so it leaves the last switch as it was.
func TestRefusedSwitchLeavesTheRecord(t *testing.T) {
	for _, tt := range []struct {
		name   string
		setup  func(r *rig)
		body   string
		locked bool
	}{
		{"bad name", func(r *rig) {}, `{"fqdn":"nodot"}`, false},
		{"compute", func(r *rig) { base.CurrentRole = nodes.RoleCompute }, `{"fqdn":"cos.example.test"}`, false},
		{"not covered", func(r *rig) { r.failOn["verify cos.example.test"] = errors.New("not covered") }, `{"fqdn":"cos.example.test"}`, false},
		{"node down", func(r *rig) { r.node("cp1", nodes.RoleCompute, status.Down) }, `{"fqdn":"cos.example.test"}`, false},
		{"busy", func(r *rig) {}, `{"fqdn":"cos.example.test"}`, true},
	} {
		r := newRig(t)
		tt.setup(r)
		if tt.locked {
			fqdnMu.Lock()
		}
		code, _ := r.call(setFqdn, http.MethodPut, tt.body, false)
		if tt.locked {
			fqdnMu.Unlock()
		}
		if code == http.StatusOK || len(r.saved) != 0 {
			t.Errorf("%s: code %d, %d writes of the switch; want a refusal and none", tt.name, code, len(r.saved))
		}
	}
}

// A switch this node left running while nothing holds the lock here was cut short with the
// API that ran it; one still running, or run by another control, is left alone.
func TestGetFqdnClosesASwitchCutShortHere(t *testing.T) {
	for _, tt := range []struct {
		name, node, want string
		locked           bool
	}{
		{"cut short here", "cc1", deffqdn.SwitchFailed, false},
		{"still running here", "cc1", deffqdn.SwitchRunning, true},
		{"running on another control", "cc2", deffqdn.SwitchRunning, false},
	} {
		r := newRig(t)
		r.sw = &deffqdn.Switch{Id: "0ff22d08", Fqdn: "cos.example.test", Node: tt.node, State: deffqdn.SwitchRunning}
		if tt.locked {
			fqdnMu.Lock()
		}
		code, resp := r.call(getFqdn, http.MethodGet, ``, false)
		if tt.locked {
			fqdnMu.Unlock()
		}
		last, _ := resp["data"].(map[string]any)["lastSwitch"].(map[string]any)
		if code != http.StatusOK || last == nil || last["state"] != tt.want || last["id"] != "0ff22d08" {
			t.Errorf("%s: code %d lastSwitch %v, want state %s", tt.name, code, last, tt.want)
		}
		if tt.want == deffqdn.SwitchFailed &&
			(len(r.saved) != 1 || !strings.Contains(r.sw.Message, "cube-cos-api on cc1 stopped before the switch finished")) {
			t.Errorf("%s: writes %+v", tt.name, r.saved)
		}
		if tt.want == deffqdn.SwitchRunning && len(r.saved) != 0 {
			t.Errorf("%s: %d writes, want none", tt.name, len(r.saved))
		}
	}
}

func TestGetFqdnWithoutASwitchYet(t *testing.T) {
	r := newRig(t)
	code, resp := r.call(getFqdn, http.MethodGet, ``, false)
	if _, found := resp["data"].(map[string]any)["lastSwitch"]; code != http.StatusOK || found {
		t.Errorf("code %d data %v, want 200 without lastSwitch", code, resp["data"])
	}
}
