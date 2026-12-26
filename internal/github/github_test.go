package github

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/coolguy1771/signalbox/api/worker"

	"github.com/coolguy1771/signalbox-sdk/adapter"
	"github.com/coolguy1771/signalbox-sdk/adapter/adaptertest"
	"github.com/coolguy1771/signalbox-sdk/credential"
)

const (
	workflowAPI = "GET /repos/acme/shop/actions/workflows/ci.yml"
	contentAPI  = "GET /repos/acme/shop/contents/.github/workflows/ci.yml"
	dispatchAPI = "POST /repos/acme/shop/actions/workflows/ci.yml/dispatches"
	runsAPI     = "GET /repos/acme/shop/actions/workflows/ci.yml/runs"
	runAPI      = "GET /repos/acme/shop/actions/runs/9"
	cancelAPI   = "POST /repos/acme/shop/actions/runs/9/cancel"
)

var sha = strings.Repeat("a", 40)

func newCall(t *testing.T, routes map[string]http.HandlerFunc) adapter.Call {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer s3cret", r.Header.Get("Authorization"))
		h, ok := routes[r.Method+" "+r.URL.EscapedPath()]
		if !ok {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.EscapedPath())
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	base, err := url.Parse(srv.URL)
	require.NoError(t, err)
	return adapter.Call{InstanceID: "gh", BaseURL: base, HTTP: srv.Client(), Credential: credential.NewSecret("", "s3cret")}
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func workflow(definition string) http.HandlerFunc {
	return reply(200, `{"content":"`+base64.StdEncoding.EncodeToString([]byte(definition))+`"}`)
}

func ready(dispatch http.HandlerFunc) map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		workflowAPI: reply(200, `{"path":".github/workflows/ci.yml"}`),
		contentAPI:  workflow("run-name: Build [${{ inputs.signalbox_correlation_id }}]\non: workflow_dispatch\n"),
		dispatchAPI: dispatch, runAPI: reply(200, `{"id":9,"head_sha":"`+sha+`"}`),
	}
}

func task() worker.CreateRunTask {
	ref := "refs/heads/main"
	return worker.CreateRunTask{
		CorrelationId: "corr_1", NativePipelineId: "acme/shop/ci.yml", Ref: &ref, Revision: sha,
		RevisionPolicy: worker.CreateRunTaskRevisionPolicyVERIFY, Inputs: map[string]any{"env": "dev"},
	}
}

func requireCode(t *testing.T, err error, code adapter.Code) {
	t.Helper()
	var refused *adapter.Refused
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, code, refused.Code)
}

func TestManifest(t *testing.T) {
	t.Parallel()
	adaptertest.CheckManifest(t, Adapter{})
}

func TestCreateDispatchesAWorkflow(t *testing.T) {
	t.Parallel()
	call := newCall(t, ready(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, map[string]any{
			"ref": "refs/heads/main", "return_run_details": true,
			"inputs": map[string]any{"signalbox_correlation_id": "corr_1", "env": "dev"},
		}, body)
		reply(200, `{"workflow_run_id":9,"html_url":"https://github.com/acme/shop/actions/runs/9"}`)(w, r)
	}))
	n, err := Adapter{}.CreatePipelineRun(t.Context(), call, task())
	require.NoError(t, err)
	assert.Equal(t, adapter.Native{ID: "acme/shop/9", URL: "https://github.com/acme/shop/actions/runs/9", Revision: sha}, n)
}

// A run without the ID in its title could never be found again.
func TestCreateRefusesAWorkflowThatCannotBeFound(t *testing.T) {
	t.Parallel()
	for _, definition := range []string{"on: workflow_dispatch\n", "run-name: Build\n", "# inputs.signalbox_correlation_id\nname: x\n"} {
		routes := ready(nil)
		delete(routes, dispatchAPI)
		routes[contentAPI] = workflow(definition)
		_, err := Adapter{}.CreatePipelineRun(t.Context(), newCall(t, routes), task())
		requireCode(t, err, worker.TaskResultCreateErrorCodePROVIDERINVALIDINPUT)
	}
}

func TestCreateRefusesBadTasks(t *testing.T) {
	t.Parallel()
	for _, change := range map[string]func(*worker.CreateRunTask){
		"exact revision": func(k *worker.CreateRunTask) { k.RevisionPolicy = worker.CreateRunTaskRevisionPolicyEXACT },
		"no ref":         func(k *worker.CreateRunTask) { k.Ref = nil },
		"reserved input": func(k *worker.CreateRunTask) { k.Inputs = map[string]any{"Signalbox_correlation_id": "x"} },
		"traversal":      func(k *worker.CreateRunTask) { k.NativePipelineId = "acme/../ci.yml" },
		"too short":      func(k *worker.CreateRunTask) { k.NativePipelineId = "acme/shop" },
	} {
		k := task()
		change(&k)
		_, err := Adapter{}.CreatePipelineRun(t.Context(), newCall(t, nil), k)
		requireCode(t, err, worker.TaskResultCreateErrorCodePROVIDERINVALIDINPUT)
	}
}

func TestCreateSeparatesRefusedFromUnclear(t *testing.T) {
	t.Parallel()
	create := func(routes map[string]http.HandlerFunc) error {
		_, err := Adapter{}.CreatePipelineRun(t.Context(), newCall(t, routes), task())
		return err
	}
	broken := ready(nil)
	broken[workflowAPI] = reply(502, "")
	requireCode(t, create(broken), worker.TaskResultCreateErrorCodePROVIDERUNAVAILABLE)
	requireCode(t, create(ready(reply(422, ""))), worker.TaskResultCreateErrorCodePROVIDERINVALIDINPUT)

	var refused *adapter.Refused
	for name, h := range map[string]http.HandlerFunc{"server error": reply(500, ""), "started without an ID": reply(204, "")} {
		err := create(ready(h))
		require.Error(t, err, name)
		assert.NotErrorAs(t, err, &refused, name)
	}
}

func TestPrimaryRateLimitIsNotADenial(t *testing.T) {
	t.Parallel()
	_, err := Adapter{}.CreatePipelineRun(t.Context(), newCall(t, ready(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(10*time.Minute).Unix(), 10))
		w.WriteHeader(http.StatusForbidden)
	})), task())
	var refused *adapter.Refused
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, worker.TaskResultCreateErrorCodePROVIDERTHROTTLED, refused.Code)
	assert.InDelta(t, 600, refused.RetryAfter.Seconds(), 5)
}

func TestFind(t *testing.T) {
	t.Parallel()
	filler := strings.Repeat(`{"id":1,"display_title":"Build [corr_10]"},`, pageSize-1)
	find := func(pages func(page string) string) (adapter.Native, error) {
		return Adapter{}.FindPipelineRun(t.Context(), newCall(t, map[string]http.HandlerFunc{runsAPI: func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "workflow_dispatch", r.URL.Query().Get("event"))
			_, _ = fmt.Fprintf(w, `{"workflow_runs":[%s]}`, pages(r.URL.Query().Get("page")))
		}}), task())
	}
	n, err := find(func(page string) string {
		if page == "1" {
			return filler + `{"id":2,"display_title":"x"}`
		}
		return `{"id":9,"display_title":"Build [corr_1]","head_sha":"` + sha + `"}`
	})
	require.NoError(t, err)
	assert.Equal(t, adapter.Native{ID: "acme/shop/9", Revision: sha}, n)

	_, err = find(func(string) string { return `{"id":1,"display_title":"Build [corr_10]"}` })
	require.ErrorIs(t, err, adapter.ErrProvenAbsent)

	_, err = find(func(string) string { return filler + `{"id":2,"display_title":"x"}` })
	require.Error(t, err)
	assert.NotErrorIs(t, err, adapter.ErrProvenAbsent, "a truncated search proves nothing")
}

func TestCancel(t *testing.T) {
	t.Parallel()
	cancel := func(id string, routes map[string]http.HandlerFunc) error {
		return Adapter{}.CancelPipelineRun(t.Context(), newCall(t, routes), worker.CancelRunTask{NativeRunId: id})
	}
	require.NoError(t, cancel("acme/shop/9", map[string]http.HandlerFunc{cancelAPI: reply(202, `{}`)}))
	require.NoError(t, cancel("acme/shop/9", map[string]http.HandlerFunc{cancelAPI: reply(409, `{}`)}), "already finished")
	requireCode(t, cancel("acme/shop/ci.yml", nil), worker.TaskResultCreateErrorCodePROVIDERINVALIDINPUT)
}

func TestResolveRef(t *testing.T) {
	t.Parallel()
	call := newCall(t, map[string]http.HandlerFunc{"GET /repos/acme/shop/commits/heads/feature/x": reply(200, `{"sha":"`+sha+`"}`)})
	got, err := Adapter{}.ResolveRef(t.Context(), call, worker.ResolveRefTask{NativeRepositoryId: "acme/shop", Ref: "refs/heads/feature/x"})
	require.NoError(t, err)
	assert.Equal(t, sha, got)
	_, err = Adapter{}.ResolveRef(t.Context(), call, worker.ResolveRefTask{NativeRepositoryId: "acme/shop", Ref: "refs/heads/../../x"})
	requireCode(t, err, worker.TaskResultCreateErrorCodePROVIDERINVALIDINPUT)
}
