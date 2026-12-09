package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/actions/scaleset"
)

var errRemoteAbsent = errors.New("the GitHub resource is absent")

type resourceResponseKey struct{}

// resourceResponse keeps provenance the SDK's NotFoundError doesn't: a
// token exchange's 404 is not a missing scale set. The context confines it
// to one call and its sequential retries, even when clients are shared.
type resourceResponse struct {
	method, suffix string
	status         int
	group          bool
	body           []byte
	bodyFailed     bool
	truncated      bool
}

func observeResource(ctx context.Context, method, suffix string, group bool) (context.Context, *resourceResponse) {
	r := &resourceResponse{method: method, suffix: suffix, group: group}
	return context.WithValue(ctx, resourceResponseKey{}, r), r
}

func (r *resourceResponse) classify(err error) error {
	if err == nil {
		return nil
	}
	if r.status == http.StatusNotFound {
		return errRemoteAbsent
	}
	// GetRunnerGroupByName in actions/scaleset v0.5.0 returns an
	// untyped error for a successful, empty list (client.go:541-545).
	if r.group && r.status == http.StatusOK && !r.bodyFailed && !r.truncated {
		var list struct {
			Count *int              `json:"count"`
			Value []json.RawMessage `json:"value"`
		}
		if json.Unmarshal(r.body, &list) == nil && list.Count != nil && *list.Count == 0 && len(list.Value) == 0 {
			return errRemoteAbsent
		}
	}
	return err
}

type observedHTTPClient struct{ scaleset.HTTPClient }

func (c observedHTTPClient) Do(req *http.Request) (*http.Response, error) {
	r, _ := req.Context().Value(resourceResponseKey{}).(*resourceResponse)
	match := r != nil && req.Method == r.method && strings.HasSuffix(req.URL.Path, r.suffix)
	if match {
		r.status, r.body, r.bodyFailed, r.truncated = 0, nil, false, false
	}
	resp, err := c.HTTPClient.Do(req)
	if err == nil && match {
		r.status = resp.StatusCode
		if r.group && resp.StatusCode == http.StatusOK && resp.Body != nil {
			resp.Body = &observedBody{ReadCloser: resp.Body, response: r}
		}
	}
	return resp, err
}

type observedBody struct {
	io.ReadCloser
	response *resourceResponse
}

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	// Capture only enough to recognize an empty group list. Oversized or
	// malformed responses can't be confirmed absent; SDK handling is unchanged.
	const maxCapture = 64 << 10
	r := b.response
	take := min(n, maxCapture-len(r.body))
	r.body = append(r.body, p[:take]...)
	r.truncated = r.truncated || take != n
	r.bodyFailed = r.bodyFailed || (err != nil && err != io.EOF)
	return n, err
}

func (b *observedBody) Close() error {
	err := b.ReadCloser.Close()
	b.response.bodyFailed = b.response.bodyFailed || err != nil
	return err
}

func (c scalesetClient) GetRunnerGroupByName(ctx context.Context, name string) (*scaleset.RunnerGroup, error) {
	ctx, response := observeResource(ctx, http.MethodGet, "/_apis/runtime/runnergroups/", true)
	group, err := c.Client.GetRunnerGroupByName(ctx, name)
	return group, response.classify(err)
}

func (c scalesetClient) GetRunnerScaleSet(ctx context.Context, groupID int, name string) (*scaleset.RunnerScaleSet, error) {
	ctx, response := observeResource(ctx, http.MethodGet, "/_apis/runtime/runnerscalesets", false)
	set, err := c.Client.GetRunnerScaleSet(ctx, groupID, name)
	return set, response.classify(err)
}

func (c scalesetClient) DeleteRunnerScaleSet(ctx context.Context, id int) error {
	ctx, response := observeResource(ctx, http.MethodDelete, "/_apis/runtime/runnerscalesets/"+strconv.Itoa(id), false)
	return response.classify(c.Client.DeleteRunnerScaleSet(ctx, id))
}
