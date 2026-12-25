package sdk

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/absmach/propeller/pkg/api/operations"
	"github.com/absmach/propeller/pkg/execution"
	"github.com/google/uuid"
)

// ExecutionClient uses direct Atom credentials, TLS verification and no
// redirects. It never inherits the legacy SDK's optional insecure transport.
type ExecutionClient struct {
	origin string
	bearer string
	client *http.Client
}

var (
	ErrExecutionRequest  = errors.New("invalid private execution request")
	ErrExecutionResponse = errors.New("private execution request failed")
	resourceID           = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
)

type ExecutionError struct{ Status int }

func (e ExecutionError) Error() string {
	return fmt.Sprintf("private execution request failed (HTTP %d)", e.Status)
}

func NewExecutionClient(origin, bearer string) (*ExecutionClient, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" || (u.Path != "" && u.Path != "/") ||
		bearer == "" || len(bearer) > 8192 || strings.IndexFunc(bearer, func(r rune) bool { return r < '!' || r > '~' || r == ',' }) >= 0 {
		return nil, ErrExecutionRequest
	}
	loopback := u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"
	if u.Scheme != "https" && (!loopback || u.Scheme != "http") {
		return nil, ErrExecutionRequest
	}

	return &ExecutionClient{origin: u.Scheme + "://" + u.Host, bearer: bearer, client: &http.Client{
		Timeout: 35 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

const triggersPath = "/triggers/"

func (c *ExecutionClient) Register(ctx context.Context, snapshot execution.Snapshot, generation int64) (operations.Acknowledgement, error) {
	var ack operations.Acknowledgement
	id := snapshot.Trigger.TriggerID
	if !resourceID.MatchString(id) {
		return ack, ErrExecutionRequest
	}
	err := c.request(ctx, triggersPath+id+"/register", operations.Registration{Generation: &generation, Snapshot: snapshot}, &ack)

	return ack, err
}

func (c *ExecutionClient) TriggerStatus(ctx context.Context, id string) (operations.TriggerStatus, error) {
	var status operations.TriggerStatus
	if !resourceID.MatchString(id) {
		return status, ErrExecutionRequest
	}
	err := c.request(ctx, triggersPath+id, nil, &status)

	return status, err
}

func (c *ExecutionClient) Version(ctx context.Context, id, version string) (operations.Version, error) {
	var v operations.Version
	if !resourceID.MatchString(id) || !resourceID.MatchString(version) {
		return v, ErrExecutionRequest
	}
	err := c.request(ctx, triggersPath+id+"/versions/"+version, nil, &v)

	return v, err
}

func (c *ExecutionClient) Activate(ctx context.Context, id string, generation, revision int64) (operations.Acknowledgement, error) {
	return c.trigger(ctx, id, "activate", generation, revision)
}

func (c *ExecutionClient) Pause(ctx context.Context, id string, generation int64) (operations.Acknowledgement, error) {
	return c.trigger(ctx, id, "pause", generation, 0)
}

func (c *ExecutionClient) Resume(ctx context.Context, id string, generation int64) (operations.Acknowledgement, error) {
	return c.trigger(ctx, id, "resume", generation, 0)
}

func (c *ExecutionClient) ListRuns(ctx context.Context, f operations.Filter) (operations.Page, error) {
	q := url.Values{}
	if !f.From.IsZero() {
		q.Set("from", f.From.Format(time.RFC3339Nano))
	}
	if !f.Until.IsZero() {
		q.Set("until", f.Until.Format(time.RFC3339Nano))
	}
	if f.Limit != 0 {
		q.Set("limit", strconv.Itoa(f.Limit))
	}
	if f.Cursor != "" {
		q.Set("cursor", f.Cursor)
	}
	if f.Status != "" {
		q.Set("status", string(f.Status))
	}
	if f.Trigger != "" {
		q.Set("trigger", f.Trigger)
	}
	var page operations.Page
	err := c.request(ctx, "/runs?"+q.Encode(), nil, &page)

	return page, err
}

func (c *ExecutionClient) GetRun(ctx context.Context, id uuid.UUID, after int64, limit int) (operations.History, error) {
	var history operations.History
	if limit == 0 {
		limit = 25
	}
	err := c.request(ctx, fmt.Sprintf("/runs/%s?after=%d&limit=%d", id, after, limit), nil, &history)

	return history, err
}

func (c *ExecutionClient) Retry(ctx context.Context, id uuid.UUID, generation int64) (operations.Acknowledgement, error) {
	return c.control(ctx, id, "retry", generation)
}

func (c *ExecutionClient) Cancel(ctx context.Context, id uuid.UUID, generation int64) (operations.Acknowledgement, error) {
	return c.control(ctx, id, "cancel", generation)
}

func (c *ExecutionClient) Metrics(ctx context.Context) (string, error) {
	var text string
	err := c.request(ctx, "/execution/metrics", nil, &text)

	return text, err
}

func (*ExecutionClient) String() string   { return "[private execution client]" }
func (*ExecutionClient) GoString() string { return "[private execution client]" }

func (c *ExecutionClient) request(ctx context.Context, path string, in, out any) error {
	var body []byte
	method := http.MethodGet
	if in != nil {
		method = http.MethodPost
		var err error
		body, err = json.Marshal(in)
		if err != nil {
			return ErrExecutionRequest
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.origin+path, bytes.NewReader(body))
	if err != nil {
		return ErrExecutionRequest
	}
	req.Header.Set("Authorization", "Bearer "+c.bearer)
	if in != nil {
		req.Header.Set("Content-Type", CTJSON)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return ErrExecutionResponse
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ExecutionError{Status: resp.StatusCode}
	}
	const maxResponse = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(data) > maxResponse {
		return ErrExecutionResponse
	}
	if metrics, ok := out.(*string); ok {
		if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
			return ErrExecutionResponse
		}
		*metrics = string(data)

		return nil
	}
	if json.Unmarshal(data, out) != nil {
		return ErrExecutionResponse
	}

	return nil
}

func (c *ExecutionClient) trigger(ctx context.Context, id, action string, generation, revision int64) (operations.Acknowledgement, error) {
	var ack operations.Acknowledgement
	if !resourceID.MatchString(id) {
		return ack, ErrExecutionRequest
	}
	err := c.request(ctx, triggersPath+id+"/"+action, operations.Command{Generation: &generation, Revision: revision}, &ack)

	return ack, err
}

func (c *ExecutionClient) control(ctx context.Context, id uuid.UUID, action string, generation int64) (operations.Acknowledgement, error) {
	var ack operations.Acknowledgement
	err := c.request(ctx, "/runs/"+id.String()+"/"+action, operations.Command{Generation: &generation}, &ack)

	return ack, err
}
