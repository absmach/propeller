// Package atomsdk provisions the Propeller control channel on Atom V2.
package atomsdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	active       = "active"
	fieldName    = "field"
	modelField   = "model"
	tenantField  = "tenant_id"
	channelModel = "PropellerChannel"
)

type Config struct {
	AtomURL string
}

type SDK interface {
	Login(ctx context.Context, identifier, secret string) (*Session, error)
}

// A Session holds the operator bearer token only for the lifetime of the command.
type Session struct {
	url    string
	client *http.Client
	token  string
}

type sdk struct{ url string }

func New(cfg Config) SDK {
	return sdk{url: strings.TrimRight(cfg.AtomURL, "/")}
}

type fields map[string]any

func (s sdk) Login(ctx context.Context, identifier, secret string) (*Session, error) {
	session := &Session{url: s.url, client: &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	var reply struct{ Token string }
	err := session.post(ctx, "/auth/login", fields{"identifier": identifier, "secret": secret, "kind": "password"}, &reply)
	if err != nil {
		return nil, fmt.Errorf("failed to sign into Atom (check the operator account and password): %w", err)
	}
	if reply.Token == "" {
		return nil, errors.New("missing Atom login token")
	}
	session.token = reply.Token

	return session, nil
}

type record struct {
	ID, Name, Status, TenantID, Kind, ExternalID, Deployment string
}

type page struct{ Items []record }

// EnsureTenant and EnsureService use preallocated IDs. A lost reply can be
// reconciled without taking ownership of an unrelated account by display name.
func (s *Session) EnsureTenant(ctx context.Context, id, name string, create bool) error {
	var tenants page
	vars := fields{"id": id}
	if err := s.gql(ctx, "tenants", `query($id:ID!){tenants(id:$id){items{id name status}}}`, vars, &tenants); err != nil {
		return err
	}
	if tenants.Items == nil {
		return errors.New("missing tenant list")
	}
	if len(tenants.Items) == 0 && create {
		var tenant record
		vars["name"] = name
		if err := s.gql(ctx, "createTenant", `mutation($id:ID!,$name:String!){createTenant(input:{id:$id,name:$name}){id name status}}`, vars, &tenant); err != nil {
			return err
		}
		tenants.Items = []record{tenant}
	}
	if len(tenants.Items) != 1 || tenants.Items[0].ID != id || tenants.Items[0].Status != active || (name != "" && tenants.Items[0].Name != name) {
		return errors.New("tenant missing, inactive or mismatched")
	}

	return nil
}

func (s *Session) EnsureService(ctx context.Context, tenant, id, name, external string, create bool) error {
	return s.checkService(ctx, tenant, id, name, external, create, false)
}

// VerifyRetiringService allows cleanup after an operator disables the account.
// It never creates or reactivates a service.
func (s *Session) VerifyRetiringService(ctx context.Context, tenant, id, name, external string) error {
	return s.checkService(ctx, tenant, id, name, external, false, true)
}

func (s *Session) EnsureChannel(ctx context.Context, tenant, deployment, name, expectedID string) (string, error) {
	var records page
	input := fields{
		tenantField: tenant, modelField: channelModel,
		"filters": []fields{{fieldName: "deployment", "op": "eq", "value": deployment}},
	}
	if err := s.gql(ctx, "appList", `query($i:JSON!){appList(input:$i)}`, fields{"i": input}, &records); err != nil {
		return "", err
	}
	if records.Items == nil {
		return "", errors.New("missing channel list")
	}
	if len(records.Items) == 0 && expectedID == "" {
		var channel record
		values := fields{"deployment": deployment, "name": name}
		err := s.gql(ctx, "appCreate", `mutation($i:JSON!){appCreate(input:$i)}`, fields{"i": fields{tenantField: tenant, modelField: channelModel, "values": values}}, &channel)
		if err != nil {
			return "", err
		}
		records.Items = []record{{ID: channel.ID, Deployment: deployment, Name: name}}
	}
	if len(records.Items) != 1 {
		return "", errors.New("expected a single control channel")
	}
	c := records.Items[0]
	if uuid.Validate(c.ID) != nil || c.Deployment != deployment || c.Name != name || (expectedID != "" && expectedID != c.ID) {
		return "", errors.New("mismatched control channel")
	}

	return c.ID, nil
}

func (s *Session) AddTenantMember(ctx context.Context, tenant, entity string) error {
	return s.mutate(ctx, "addTenantMember", `mutation($tid:ID!,$eid:ID!){
		addTenantMember(tenantId:$tid,entityId:$eid,roles:["propeller"])
	}`, fields{"tid": tenant, "eid": entity})
}

func (s *Session) Allowed(ctx context.Context, tenant, channel, entity, action string) (bool, error) {
	var decision struct{ Allowed *bool }
	check := fields{"subjectId": entity, modelField: channelModel, "id": channel, "action": action, "tenantId": tenant}
	if err := s.gql(ctx, "authzCheck", `mutation($i:AuthzCheckInput!){authzCheck(input:$i){allowed}}`, fields{"i": check}, &decision); err != nil {
		return false, err
	}
	if decision.Allowed == nil {
		return false, errors.New("missing channel decision")
	}

	return *decision.Allowed, nil
}

// SetParticipant changes the channel's set only if necessary, including
// when a previous appMembers mutation committed but the reply was lost.
func (s *Session) SetParticipant(ctx context.Context, tenant, channel, entity string, assigned bool) error {
	member, err := s.participant(ctx, tenant, channel, entity)
	if err != nil {
		return err
	}
	if member != assigned {
		input := fields{tenantField: tenant, modelField: channelModel, "id": channel, fieldName: "participants", "member": entity, "remove": !assigned}
		var changed record
		if err := s.gql(ctx, "appMembers", `mutation($i:JSON!){appMembers(input:$i)}`, fields{"i": input}, &changed); err != nil {
			return err
		}
		if changed.ID != channel {
			return errors.New("unexpected channel membership response")
		}
	}
	// A disabled account may already be denied by policy even when
	// the assignment still exists. Check the set itself on removal.
	if member && !assigned {
		present, err := s.participant(ctx, tenant, channel, entity)
		if err != nil {
			return err
		}
		if present {
			return errors.New("channel membership removal unconfirmed")
		}
	}

	return s.CheckChannelAccess(ctx, tenant, channel, entity, assigned)
}

// CheckChannelAccess verifies both broker operations without changing grants.
func (s *Session) CheckChannelAccess(ctx context.Context, tenant, channel, entity string, assigned bool) error {
	for _, action := range []string{"publish", "subscribe"} {
		ok, err := s.Allowed(ctx, tenant, channel, entity, action)
		if err != nil {
			return err
		}
		if ok != assigned {
			return fmt.Errorf("unexpected channel decision for %s, inspect the assignment and policy in Atom", action)
		}
	}

	return nil
}

func (s *Session) DeleteChannel(ctx context.Context, tenant, id string) error {
	return s.mutate(ctx, "appDelete", `mutation($i:JSON!){appDelete(input:$i)}`, fields{"i": fields{tenantField: tenant, modelField: channelModel, "id": id}})
}

func (s *Session) DeleteEntity(ctx context.Context, id string) error {
	return s.mutate(ctx, "deleteEntity", `mutation($id:ID!){deleteEntity(id:$id)}`, fields{"id": id})
}

type SharedKey struct {
	CredentialID string
	Key          string
}

func (s *Session) ActiveKeys(ctx context.Context, entity string) ([]string, error) {
	var credentials page
	if err := s.gql(ctx, "credentials", `query($id:ID!){credentials(entityId:$id){items{id kind status}}}`, fields{"id": entity}, &credentials); err != nil {
		return nil, err
	}
	if credentials.Items == nil {
		return nil, errors.New("missing credential list")
	}
	var ids []string
	for _, c := range credentials.Items {
		if c.Kind == "shared_key" && c.Status == active {
			if uuid.Validate(c.ID) != nil {
				return nil, errors.New("invalid credential id")
			}
			ids = append(ids, c.ID)
		}
	}

	return ids, nil
}

// CreateSharedKey supplies a locally generated, journaled MQTT password.
// Atom allocates an independent credential ID on every create.
func (s *Session) CreateSharedKey(ctx context.Context, entity, secret string) (SharedKey, error) {
	if secret == "" {
		return SharedKey{}, errors.New("missing shared key")
	}
	var key SharedKey
	err := s.gql(ctx, "createSharedKey", `mutation($id:ID!,$key:String!){createSharedKey(entityId:$id,input:{description:"Propeller MQTT",key:$key}){credentialId key}}`, fields{"id": entity, "key": secret}, &key)
	if err != nil {
		return SharedKey{}, err
	}
	if key.Key != secret || uuid.Validate(key.CredentialID) != nil {
		return SharedKey{}, errors.New("invalid shared key response")
	}

	return key, nil
}

func (s *Session) RevealSharedKey(ctx context.Context, entity, id string) (SharedKey, error) {
	var key SharedKey
	err := s.gql(ctx, "revealSharedKey", `mutation($id:ID!,$cid:ID!){revealSharedKey(entityId:$id,credentialId:$cid){credentialId key}}`, fields{"id": entity, "cid": id}, &key)
	if err != nil {
		return SharedKey{}, err
	}
	if key.Key == "" || key.CredentialID != id || uuid.Validate(id) != nil {
		return SharedKey{}, errors.New("invalid shared key response")
	}

	return key, nil
}

func (s *Session) Revoke(ctx context.Context, entity, id string) error {
	return s.mutate(ctx, "revokeCredential", `mutation($id:ID!,$cid:ID!){revokeCredential(entityId:$id,credentialId:$cid)}`, fields{"id": entity, "cid": id})
}

func (s *Session) checkService(ctx context.Context, tenant, id, name, external string, create, retiring bool) error {
	var entities page
	vars := fields{"id": id, "tid": tenant}
	if err := s.gql(ctx, "entities", `query($tid:ID!,$id:String!){
		entities(tenantId:$tid,id:$id,kind:service){items{id kind name status tenantId externalId}}
	}`, vars, &entities); err != nil {
		return err
	}
	if entities.Items == nil {
		return errors.New("missing service list")
	}
	if len(entities.Items) == 0 && create {
		var entity record
		vars["name"] = name
		vars["external"] = external
		if err := s.gql(ctx, "createEntity", `mutation($tid:ID!,$id:ID!,$name:String!,$external:String!){
			createEntity(input:{id:$id,kind:service,name:$name,tenantId:$tid,externalId:$external}){id kind name status tenantId externalId}
		}`, vars, &entity); err != nil {
			return err
		}
		entities.Items = []record{entity}
	}
	want := record{ID: id, TenantID: tenant, Kind: "service", Status: active, Name: name, ExternalID: external}
	if retiring && len(entities.Items) == 1 {
		switch status := entities.Items[0].Status; status {
		case "inactive", "suspended":
			want.Status = status
		}
	}
	if len(entities.Items) != 1 || entities.Items[0] != want {
		return errors.New("service account missing, inactive or mismatched")
	}

	return nil
}

// Membership and permission are separate. A removed tenant role can hide a
// still-present participant, which would regain access if the role returned.
func (s *Session) participant(ctx context.Context, tenant, channel, entity string) (bool, error) {
	input := fields{tenantField: tenant, modelField: channelModel, "id": channel, fieldName: "participants", "limit": 500}
	var after string
	for {
		var result struct {
			Items []record
			Next  *string
		}
		if err := s.gql(ctx, "appListMembers", `query($i:JSON!){appListMembers(input:$i)}`, fields{"i": input}, &result); err != nil {
			return false, err
		}
		if result.Items == nil {
			return false, errors.New("missing channel participants")
		}
		for _, item := range result.Items {
			if item.ID == entity {
				return true, nil
			}
		}
		if result.Next == nil {
			return false, nil
		}
		if uuid.Validate(*result.Next) != nil || *result.Next <= after {
			return false, errors.New("invalid member cursor")
		}
		after = *result.Next
		input["after"] = after
	}
}

type rateLimitError struct{ delay time.Duration }

func (*rateLimitError) Error() string { return "unexpected Atom HTTP status 429" }

func (s *Session) post(ctx context.Context, path string, payload, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url+path, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid Atom URL")
	}
	req.Header.Set("Content-Type", "application/json")
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return errors.New("failed to connect to Atom")
	}
	defer resp.Body.Close()
	// Neither HTTP nor GraphQL error text is safe to print. Servers may
	// reflect variables, including keys and the login secret.
	if resp.StatusCode == http.StatusTooManyRequests {
		// Atom returns a delta in seconds. Refuse to wait for unbounded
		// periods or spin on malformed responses.
		if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds >= 0 && seconds <= 60 {
			return &rateLimitError{delay: time.Duration(seconds) * time.Second}
		}
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected Atom HTTP status %d", resp.StatusCode)
	}
	if json.NewDecoder(resp.Body).Decode(out) != nil {
		return errors.New("invalid Atom response")
	}

	return nil
}

func (s *Session) gql(ctx context.Context, op, query string, vars fields, out any) error {
	var response struct {
		Data   map[string]json.RawMessage
		Errors []struct{ Extensions struct{ Code string } }
	}
	for attempt := 0; ; attempt++ {
		err := s.post(ctx, "/graphql", fields{"query": query, "variables": vars}, &response)
		if err == nil {
			break
		}
		// Atom exposes permission checks as GraphQL mutations. They are
		// read-only. Never retry a credential or membership change here.
		var limited *rateLimitError
		read := strings.HasPrefix(query, "query(") || op == "authzCheck"
		if !read || attempt >= 2 || !errors.As(err, &limited) {
			return fmt.Errorf("%s: %w", op, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(limited.delay):
		}
	}
	if len(response.Errors) != 0 {
		switch code := response.Errors[0].Extensions.Code; code {
		case "BAD_REQUEST", "CONFLICT", "FORBIDDEN", "UNAUTHORIZED", "NOT_FOUND":
			return fmt.Errorf("request to Atom %s failed (%s)", op, code)
		default:
			return fmt.Errorf("request to Atom %s failed", op)
		}
	}
	data := response.Data[op]
	if len(data) == 0 || string(data) == "null" || json.Unmarshal(data, out) != nil {
		return fmt.Errorf("invalid Atom %s response", op)
	}

	return nil
}

func (s *Session) mutate(ctx context.Context, op, query string, vars fields) error {
	var ok bool
	if err := s.gql(ctx, op, query, vars, &ok); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("request to Atom %s refused", op)
	}

	return nil
}
