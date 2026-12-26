// Package github starts, finds and stops GitHub Actions runs, and resolves refs.
//
// A native repository ID is "owner/repo", a pipeline is "owner/repo/workflow" with
// the workflow's numeric ID or file name, and a run is "owner/repo/run-id".
package github

import (
	"bytes"
	"context"
	_ "embed" // For the manifest.
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/coolguy1771/signalbox/api/worker"

	"github.com/coolguy1771/signalbox-sdk/adapter"
)

const (
	// inputCorrelation is the input that a workflow must declare and also use in
	// its run-name. The title is the only place where the API shows an input.
	inputCorrelation = "signalbox_correlation_id"
	reservedPrefix   = "signalbox_"
	apiVersion       = "2022-11-28"
	pageSize         = 100
	maxPages         = 10 // GitHub returns at most 1000 results for a filtered list.
)

//go:embed manifest.json
var manifestJSON []byte

var manifest = func() (m adapter.Manifest) {
	if err := json.Unmarshal(manifestJSON, &m); err != nil {
		panic(err) // The file is compiled in, and a test reads it.
	}
	return m
}()

// Adapter implements the CI and SCM contracts for GitHub.
type Adapter struct{}

var (
	_ adapter.PipelineRunCreator   = Adapter{}
	_ adapter.PipelineRunFinder    = Adapter{}
	_ adapter.PipelineRunCanceller = Adapter{}
	_ adapter.RefResolver          = Adapter{}
)

// Manifest implements adapter.Adapter.
func (Adapter) Manifest() adapter.Manifest { return manifest }

// CreatePipelineRun dispatches a workflow.
func (Adapter) CreatePipelineRun(ctx context.Context, call adapter.Call, task worker.CreateRunTask) (adapter.Native, error) {
	if task.RevisionPolicy == worker.CreateRunTaskRevisionPolicyEXACT {
		return adapter.Native{}, invalid("GitHub dispatches a ref and not an exact commit")
	}
	if task.Ref == nil {
		return adapter.Native{}, invalid("a workflow dispatch needs a ref")
	}
	id, err := split(task.NativePipelineId, 3)
	if err != nil {
		return adapter.Native{}, err
	}
	inputs := map[string]any{inputCorrelation: task.CorrelationId}
	for name, value := range task.Inputs {
		if strings.HasPrefix(strings.ToLower(name), reservedPrefix) {
			return adapter.Native{}, invalid("an input uses a reserved name")
		}
		inputs[name] = value
	}
	if err := checkRunName(ctx, call, id, *task.Ref); err != nil {
		return adapter.Native{}, adapter.NotSent(err)
	}

	body, err := json.Marshal(map[string]any{"ref": *task.Ref, "inputs": inputs, "return_run_details": true})
	if err != nil {
		return adapter.Native{}, invalid("the inputs are not valid JSON")
	}
	res, err := post(ctx, call, repo(call, id, "actions", "workflows", id[2], "dispatches"), body)
	if err != nil {
		return adapter.Native{}, err
	}
	if err := check(res); err != nil {
		return adapter.Native{}, err
	}
	var started struct {
		ID  int64  `json:"workflow_run_id"`
		URL string `json:"html_url"`
	}
	// An older GitHub Enterprise Server answers 204 without an ID. The run did
	// start, so this must not look like a refusal.
	if json.Unmarshal(res.Body, &started) != nil || started.ID == 0 {
		return adapter.Native{}, errors.New("github returned no run ID")
	}
	n := native(id, run{ID: started.ID, HTMLURL: started.URL})
	// The commit is useful but not essential, so a failure here changes nothing.
	var details run
	if err := get(ctx, call, repo(call, id, "actions", "runs", strconv.FormatInt(started.ID, 10)), &details); err == nil {
		n.Revision = details.HeadSHA
	}
	return n, nil
}

// checkRunName makes sure that a later lookup can find the run. Without the ID in
// the title, a lookup would wrongly prove that the run never started, and it would
// be started again.
func checkRunName(ctx context.Context, call adapter.Call, id []string, ref string) error {
	var workflow struct{ Path string }
	if err := get(ctx, call, repo(call, id, "actions", "workflows", id[2]), &workflow); err != nil {
		return err
	}
	path := strings.Split(workflow.Path, "/")
	if err := segments(path); err != nil {
		return err
	}
	u := repo(call, id, append([]string{"contents"}, path...)...)
	u.RawQuery = url.Values{"ref": {ref}}.Encode()
	var file struct{ Content []byte } // GitHub sends base64, as encoding/json expects.
	if err := get(ctx, call, u, &file); err != nil {
		return err
	}
	var definition struct {
		RunName string `yaml:"run-name"`
	}
	if err := yaml.Unmarshal(file.Content, &definition); err != nil {
		return invalid("the workflow file is not valid YAML")
	}
	if !strings.Contains(definition.RunName, "inputs."+inputCorrelation) {
		return invalid("the workflow's run-name does not contain inputs." + inputCorrelation)
	}
	return nil
}

type run struct {
	ID           int64  `json:"id"`
	HTMLURL      string `json:"html_url"`
	HeadSHA      string `json:"head_sha"`
	DisplayTitle string `json:"display_title"`
}

func native(id []string, r run) adapter.Native {
	return adapter.Native{ID: fmt.Sprintf("%s/%s/%d", id[0], id[1], r.ID), URL: r.HTMLURL, Revision: r.HeadSHA}
}

// FindPipelineRun searches the titles of dispatched runs, newest first.
func (Adapter) FindPipelineRun(ctx context.Context, call adapter.Call, task worker.CreateRunTask) (adapter.Native, error) {
	id, err := split(task.NativePipelineId, 3)
	if err != nil {
		return adapter.Native{}, err
	}
	u := repo(call, id, "actions", "workflows", id[2], "runs")
	for page := 1; page <= maxPages; page++ {
		u.RawQuery = url.Values{"event": {"workflow_dispatch"}, "per_page": {strconv.Itoa(pageSize)}, "page": {strconv.Itoa(page)}}.Encode()
		var list struct {
			Runs []run `json:"workflow_runs"`
		}
		if err := get(ctx, call, u, &list); err != nil {
			return adapter.Native{}, err
		}
		for _, r := range list.Runs {
			if titled(r.DisplayTitle, task.CorrelationId) {
				return native(id, r), nil
			}
		}
		if len(list.Runs) < pageSize {
			return adapter.Native{}, adapter.ErrProvenAbsent
		}
	}
	return adapter.Native{}, errors.New("the run could be older than the runs that were searched")
}

// titled looks for a whole word, so that corr_1 does not match corr_10.
func titled(title, correlation string) bool {
	return slices.Contains(strings.FieldsFunc(title, func(r rune) bool {
		return r != '_' && r != '-' && (r < '0' || r > '9') && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z')
	}), correlation)
}

// CancelPipelineRun stops a run.
func (Adapter) CancelPipelineRun(ctx context.Context, call adapter.Call, task worker.CancelRunTask) error {
	id, err := split(task.NativeRunId, 3)
	if err != nil {
		return err
	}
	if _, err := strconv.ParseUint(id[2], 10, 63); err != nil {
		return invalid("the run ID is not valid")
	}
	res, err := post(ctx, call, repo(call, id, "actions", "runs", id[2], "cancel"), nil)
	if err != nil {
		return err
	}
	if res.StatusCode == http.StatusConflict {
		return nil // The run has already finished.
	}
	return check(res)
}

var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// ResolveRef returns the commit that a branch or tag points to.
func (Adapter) ResolveRef(ctx context.Context, call adapter.Call, task worker.ResolveRefTask) (string, error) {
	id, err := split(task.NativeRepositoryId, 2)
	if err != nil {
		return "", err
	}
	ref := strings.Split(strings.TrimPrefix(task.Ref, "refs/"), "/")
	if err := segments(ref); err != nil {
		return "", err
	}
	var commit struct{ SHA string }
	if err := get(ctx, call, repo(call, id, append([]string{"commits"}, ref...)...), &commit); err != nil {
		return "", err
	}
	if !fullSHA.MatchString(commit.SHA) {
		return "", errors.New("github returned no commit SHA")
	}
	return commit.SHA, nil
}

func split(id string, n int) ([]string, error) {
	parts := strings.Split(id, "/")
	if len(parts) != n {
		return nil, invalid("the native ID is not valid")
	}
	return parts, segments(parts)
}

// segments refuses path elements that could lead to another endpoint.
func segments(parts []string) error {
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return invalid("the native ID is not valid")
		}
	}
	return nil
}

func repo(call adapter.Call, id []string, path ...string) *url.URL {
	elements := []string{"repos", url.PathEscape(id[0]), url.PathEscape(id[1])}
	for _, p := range path {
		elements = append(elements, url.PathEscape(p))
	}
	return call.BaseURL.JoinPath(elements...) //nolint:gosec // segments refuses dot elements, and each one is escaped.
}

func invalid(message string) error {
	return &adapter.Refused{Code: worker.TaskResultCreateErrorCodePROVIDERINVALIDINPUT, Err: errors.New(message)}
}

// check knows that GitHub answers 403 when the primary rate limit is used up. The
// limit resets at a time given in seconds since 1970.
func check(res *adapter.Response) error {
	limited := res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusTooManyRequests
	if limited && res.Header.Get("X-Ratelimit-Remaining") == "0" {
		wait := time.Minute
		if reset, err := strconv.ParseInt(res.Header.Get("X-Ratelimit-Reset"), 10, 64); err == nil {
			wait = min(max(time.Until(time.Unix(reset, 0)), time.Second), time.Hour)
		}
		return &adapter.Refused{Code: worker.TaskResultCreateErrorCodePROVIDERTHROTTLED, RetryAfter: wait, Err: errors.New("rate limit used up")}
	}
	return adapter.CheckResponse(res)
}

func authorize(call adapter.Call) func(*http.Request) {
	return func(r *http.Request) {
		r.Header.Set("Accept", "application/vnd.github+json")
		r.Header.Set("Authorization", "Bearer "+call.Credential.Reveal())
		r.Header.Set("X-GitHub-Api-Version", apiVersion)
	}
}

func get(ctx context.Context, call adapter.Call, u *url.URL, out any) error {
	return call.GetJSON(ctx, u, authorize(call), check, out)
}

func post(ctx context.Context, call adapter.Call, u *url.URL, body []byte) (*adapter.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	authorize(call)(req)
	return call.Do(req)
}
