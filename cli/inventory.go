package cli

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/absmach/propeller/pkg/atomsdk"
	"github.com/google/uuid"
	"github.com/pelletier/go-toml"
)

const (
	pending        = "pending"
	ready          = "ready"
	revoked        = "revoked"
	filePermission = 0o600
)

// This journal contains identifiers and intent, never the secrets themselves.
type inventory struct {
	Version     int         `toml:"version"`
	Deployment  string      `toml:"deployment"`
	TenantID    string      `toml:"tenant_id"`
	TenantName  string      `toml:"tenant_name"`
	ChannelID   string      `toml:"channel_id"`
	ChannelName string      `toml:"channel_name"`
	Components  []component `toml:"components"`
}

type component struct {
	Label        string `toml:"label"`
	Name         string `toml:"name"`
	EntityID     string `toml:"entity_id"`
	CredentialID string `toml:"credential_id"`
	Phase        string `toml:"phase"`
	IssueHash    string `toml:"issue_hash,omitempty"`
}

func (d *inventory) find(label string) *component {
	for i := range d.Components {
		if d.Components[i].Label == label {
			return &d.Components[i]
		}
	}

	return nil
}

func (d *inventory) add(label, name string) {
	d.Components = append(d.Components, component{Label: label, Name: cmp.Or(name, label+"-"+d.Deployment), EntityID: uuid.NewString(), Phase: pending})
}

// Lock the directory, which survives atomic replacement of the files inside.
func lockDeployment(file string) (*os.File, error) {
	dir := file + ".d"
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("credential directory must be private (0700) and cannot be a symlink")
	}
	lock, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()

		return nil, fmt.Errorf("cannot lock inventory: %w", err)
	}

	return lock, nil
}

var validLabel = regexp.MustCompile(`^(manager|proxy|coordinator|proplet-[1-9]\d*)$`)

func readInventory(file string) (*inventory, error) {
	info, err := os.Lstat(file)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("expected a private V2 inventory (0600), use a new path for V1 upgrades")
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var d inventory
	if toml.Unmarshal(data, &d) != nil || d.Version != 2 || uuid.Validate(d.Deployment) != nil || uuid.Validate(d.TenantID) != nil || (d.ChannelID != "" && uuid.Validate(d.ChannelID) != nil) || d.find(manager) == nil {
		return nil, errors.New("invalid V2 inventory, restore a backup or provision a fresh path")
	}
	seen := map[string]bool{}
	for _, c := range d.Components {
		if !validLabel.MatchString(c.Label) || seen[c.Label] || seen[c.EntityID] || uuid.Validate(c.EntityID) != nil || !slices.Contains([]string{pending, ready, rotate, revoke, revoked}, c.Phase) || (c.Phase != pending && uuid.Validate(c.CredentialID) != nil) {
			return nil, errors.New("invalid component inventory")
		}
		if c.IssueHash != "" {
			hash, err := base64.RawURLEncoding.DecodeString(c.IssueHash)
			if err != nil || len(hash) != sha256.Size || (c.Phase != pending && c.Phase != rotate && c.Phase != revoke) {
				return nil, errors.New("invalid pending key request")
			}
		}
		seen[c.Label], seen[c.EntityID] = true, true
	}

	return &d, nil
}

func (d *inventory) save(path string) error {
	data, err := toml.Marshal(d)
	if err != nil {
		return err
	}

	return writeConfigFile(path, data)
}

func (d *inventory) syncComponent(ctx context.Context, s *atomsdk.Session, file string, c *component, retry bool) error {
	path := filepath.Join(file+".d", c.Label+".toml")
	external := "propeller/" + d.Deployment + "/" + c.Label
	if c.Phase == revoke || c.Phase == revoked {
		if err := s.VerifyRetiringService(ctx, d.TenantID, c.EntityID, c.Name, external); err != nil {
			return err
		}
	} else if err := s.EnsureService(ctx, d.TenantID, c.EntityID, c.Name, external, c.Phase == pending); err != nil {
		return err
	}
	err := d.reconcileCredential(ctx, s, file, path, c, retry)
	if err == nil || c.Phase != pending {
		return err
	}
	// The grant may have committed even when its response was lost. Fail
	// closed on incomplete enrollment, without touching ready deployments.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 75*time.Second)
	defer cancel()
	unassign := s.SetParticipant(cleanup, d.TenantID, d.ChannelID, c.EntityID, false)
	if unassign != nil {
		unassign = fmt.Errorf("channel access removal unconfirmed, inspect Atom before resuming: %w", unassign)
	}
	remove := os.Remove(path)
	if errors.Is(remove, os.ErrNotExist) {
		remove = nil
	}

	return errors.Join(err, unassign, remove)
}

func (d *inventory) reconcileCredential(ctx context.Context, s *atomsdk.Session, file, path string, c *component, retry bool) error {
	keys, err := s.ActiveKeys(ctx, c.EntityID)
	if err != nil {
		return err
	}
	if c.Phase == revoke || c.Phase == revoked {
		if err := d.revokeComponent(ctx, s, c, keys, path); err != nil {
			return err
		}
		c.Phase = revoked
		c.IssueHash = ""

		return nil
	}
	// Only a new enrollment may grant access. An operator may have
	// deliberately removed the service from this channel between runs.
	if c.Phase == ready || c.Phase == rotate {
		if err := s.CheckChannelAccess(ctx, d.TenantID, d.ChannelID, c.EntityID, true); err != nil {
			return err
		}
	}
	key, err := d.obtainKey(ctx, s, file, c, keys, retry)
	if err != nil {
		return err
	}
	if c.Phase == pending {
		if err := s.AddTenantMember(ctx, d.TenantID, c.EntityID); err != nil {
			return err
		}
		if err := verifyActiveKeys(ctx, s, c.EntityID, key.CredentialID); err != nil {
			return err
		}
		if err := s.SetParticipant(ctx, d.TenantID, d.ChannelID, c.EntityID, true); err != nil {
			return err
		}
		if err := verifyActiveKeys(ctx, s, c.EntityID, key.CredentialID); err != nil {
			return err
		}
	}
	if c.Phase == rotate {
		if err := s.CheckChannelAccess(ctx, d.TenantID, d.ChannelID, c.EntityID, true); err != nil {
			return err
		}
	}
	if err := d.writeBrokerConfig(path, c, key.Key); err != nil {
		return err
	}
	if c.Phase == rotate && slices.Contains(keys, c.CredentialID) {
		if err := s.Revoke(ctx, c.EntityID, c.CredentialID); err != nil {
			return err
		}
	}
	if c.Phase == rotate {
		if err := verifyActiveKeys(ctx, s, c.EntityID, key.CredentialID); err != nil {
			return err
		}
	}
	c.CredentialID = key.CredentialID
	c.Phase = ready
	c.IssueHash = ""

	return nil
}

func fingerprint(secret string) string {
	digest := sha256.Sum256([]byte(secret))

	return base64.RawURLEncoding.EncodeToString(digest[:])
}

// Atom can issue multiple keys and has no idempotency key for this mutation.
// Journal a fingerprint before sending. A lost reply permits recovery only
// of that exact secret. An outstanding request might still be in flight.
func (d *inventory) obtainKey(ctx context.Context, s *atomsdk.Session, file string, c *component, keys []string, retry bool) (atomsdk.SharedKey, error) {
	id, err := c.candidate(keys)
	if err != nil {
		return atomsdk.SharedKey{}, err
	}
	if id != "" {
		key, err := s.RevealSharedKey(ctx, c.EntityID, id)
		if err != nil {
			return atomsdk.SharedKey{}, err
		}
		if c.Phase != ready && fingerprint(key.Key) != c.IssueHash {
			return atomsdk.SharedKey{}, errors.New("unexpected shared key, inspect the dedicated account")
		}

		return key, nil
	}
	if c.IssueHash != "" && !retry {
		return atomsdk.SharedKey{}, errors.New("key issuance unconfirmed, wait for Atom to finish and see the provisioning recovery guide")
	}
	var raw [32]byte
	rand.Read(raw[:])
	secret := base64.RawURLEncoding.EncodeToString(raw[:])
	c.IssueHash = fingerprint(secret)
	if err := d.save(file); err != nil {
		return atomsdk.SharedKey{}, err
	}
	key, err := s.CreateSharedKey(ctx, c.EntityID, secret)
	if err != nil {
		return atomsdk.SharedKey{}, err
	}
	if err := verifyActiveKeys(ctx, s, c.EntityID, append(slices.Clone(keys), key.CredentialID)...); err != nil {
		return atomsdk.SharedKey{}, err
	}

	return key, nil
}

func verifyActiveKeys(ctx context.Context, s *atomsdk.Session, entity string, expected ...string) error {
	actual, err := s.ActiveKeys(ctx, entity)
	if err != nil {
		return err
	}
	slices.Sort(actual)
	slices.Sort(expected)
	if !slices.Equal(actual, expected) {
		return errors.New("unexpected active shared keys, inspect the dedicated account before resuming")
	}

	return nil
}

func (c component) candidate(keys []string) (string, error) {
	if c.Phase == ready {
		if len(keys) != 1 || keys[0] != c.CredentialID {
			return "", errors.New("active MQTT credential changed, refusing to replace or restore it")
		}

		return c.CredentialID, nil
	}
	var candidate string
	for _, id := range keys {
		if id == c.CredentialID {
			continue
		}
		if candidate != "" {
			return "", errors.New("multiple unexpected active shared keys, inspect this dedicated account")
		}
		candidate = id
	}

	if candidate != "" && c.IssueHash == "" {
		return "", errors.New("unexpected active credential without an outstanding key request")
	}
	if c.Phase == rotate && candidate == "" && !slices.Contains(keys, c.CredentialID) {
		return "", errors.New("previous shared key disappeared during rotation")
	}

	return candidate, nil
}

func (d *inventory) revokeComponent(ctx context.Context, s *atomsdk.Session, c *component, keys []string, path string) error {
	if err := s.SetParticipant(ctx, d.TenantID, d.ChannelID, c.EntityID, false); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if slices.Contains(keys, c.CredentialID) {
		if err := s.Revoke(ctx, c.EntityID, c.CredentialID); err != nil {
			return err
		}
	}
	if c.IssueHash != "" {
		if err := c.revokeReplacement(ctx, s, keys); err != nil {
			return err
		}
	}

	return verifyActiveKeys(ctx, s, c.EntityID)
}

// An interrupted rotation may also have committed one replacement.
// Never revoke an unrelated credential, even on a dedicated account.
func (c component) revokeReplacement(ctx context.Context, s *atomsdk.Session, keys []string) error {
	id, err := c.candidate(keys)
	if err != nil || id == "" {
		return err
	}
	key, err := s.RevealSharedKey(ctx, c.EntityID, id)
	if err != nil {
		return err
	}
	if fingerprint(key.Key) != c.IssueHash {
		return errors.New("unexpected shared key during revocation, inspect the dedicated account")
	}

	return s.Revoke(ctx, c.EntityID, id)
}

func (d *inventory) writeBrokerConfig(path string, c *component, key string) error {
	section := c.Label
	if strings.HasPrefix(section, "proplet-") {
		section = proplet
	}
	// api_key is the existing runtime's MQTT password field. No Atom API
	// access token or operator credential goes into this file.
	data, err := toml.Marshal(map[string]map[string]string{section: {
		"tenant_id": d.TenantID, "channel_id": d.ChannelID, "entity_id": c.EntityID, "api_key": key,
	}})
	if err != nil {
		return err
	}

	return writeConfigFile(path, data)
}
