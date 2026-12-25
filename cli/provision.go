package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"

	"github.com/absmach/propeller/pkg/atomsdk"
	"github.com/charmbracelet/huh"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

var atomSDK atomsdk.SDK

func SetAtomSDK(s atomsdk.SDK) {
	atomSDK = s
}

const (
	provision          = "provision"
	addProxyCommand    = "add-proxy"
	addPropletsCommand = "add-proplets"
	manager            = "manager"
	proxy              = "proxy"
	proplet            = "proplet"
	rotate             = "rotate"
	revoke             = "revoke"
)

type provisionOptions struct {
	file            string
	withoutProxy    bool
	withCoordinator bool
	total           int
	tenantID        string
	retryIssuance   string
}

func NewProvisionCmd() *cobra.Command {
	opts := new(provisionOptions)
	cmd := &cobra.Command{
		Use: provision, Short: "Create or resume an Atom V2 deployment",
		Long: `Create an Atom V2 tenant, control channel and dedicated MQTT accounts.
Set PROPELLER_ATOM_IDENTIFIER and PROPELLER_ATOM_SECRET for unattended operation.
The inventory is for the operator. Mount only one file from <inventory>.d per service.`,
		Args: cobra.NoArgs, RunE: opts.run,
	}
	cmd.PersistentFlags().StringVarP(&opts.file, "file-name", "f", "config.toml", "Operator inventory")
	cmd.Flags().BoolVar(&opts.withoutProxy, "without-proxy", false, "Provision the Proxy later with add-proxy")
	cmd.Flags().BoolVar(&opts.withCoordinator, "with-coordinator", false, "Include a dedicated FL demo coordinator account")
	cmd.Flags().StringVar(&opts.retryIssuance, "retry-issuance", "", "Retry one slot after verifying its outstanding Atom request failed without issuing a key")
	cmd.Flags().StringVar(&opts.tenantID, "tenant-id", "", "Use this existing Atom tenant UUID")
	cmd.AddCommand(opts.addProplets(), opts.addProxy())
	for _, action := range []string{rotate, revoke} {
		cmd.AddCommand(&cobra.Command{Use: action + " <manager|proxy|proplet-N|coordinator>", Short: action + " one broker credential", Args: cobra.ExactArgs(1), RunE: opts.run})
	}

	return cmd
}

func loginOperator(ctx context.Context) (*atomsdk.Session, error) {
	id, secret := os.Getenv("PROPELLER_ATOM_IDENTIFIER"), os.Getenv("PROPELLER_ATOM_SECRET")
	if id == "" && secret == "" {
		form := huh.NewForm(huh.NewGroup(
			huh.NewInput().Title("Atom operator username or email").Value(&id),
			huh.NewInput().Title("Atom password").EchoMode(huh.EchoModePassword).Value(&secret),
		))
		if err := form.Run(); err != nil {
			return nil, err
		}
	}
	if id == "" || secret == "" {
		return nil, errors.New("supply both PROPELLER_ATOM_IDENTIFIER and PROPELLER_ATOM_SECRET")
	}

	return atomSDK.Login(ctx, id, secret)
}

func (o *provisionOptions) run(cmd *cobra.Command, args []string) error {
	cmd.SilenceUsage = true
	lock, err := lockDeployment(o.file)
	if err != nil {
		return err
	}
	defer lock.Close()
	d, err := readInventory(o.file)
	if errors.Is(err, os.ErrNotExist) && cmd.Name() == provision {
		d, err = o.initial()
	}
	if err != nil {
		return err
	}
	var previous component
	if cmd.Name() == rotate {
		if c := d.find(args[0]); c != nil {
			previous = *c
		}
	}
	if err := o.plan(d, cmd.Name(), args); err != nil {
		return err
	}
	session, err := loginOperator(cmd.Context())
	if err != nil {
		return err
	}
	// Only a resumed rotation may adopt an already-issued replacement.
	// Check the previous state before recording a new rotation intent.
	if previous.Phase == ready {
		keys, err := session.ActiveKeys(cmd.Context(), previous.EntityID)
		if err != nil {
			return err
		}
		if _, err := previous.candidate(keys); err != nil {
			return err
		}
		if err := session.CheckChannelAccess(cmd.Context(), d.TenantID, d.ChannelID, previous.EntityID, true); err != nil {
			return fmt.Errorf("%s: %w", previous.Label, err)
		}
	}
	// Persist all IDs and pending changes before any mutation.
	if err := d.save(o.file); err != nil {
		return err
	}
	if err := d.apply(cmd.Context(), session, o.file, cmd.Name(), args, o.retryIssuance); err != nil {
		return err
	}
	logSuccessCmd(*cmd, "Atom V2 inventory updated. Recreate affected services to reload their MQTT credentials.")

	return nil
}

func (o *provisionOptions) initial() (*inventory, error) {
	entries, err := os.ReadDir(o.file + ".d")
	if err != nil {
		return nil, err
	}
	if len(entries) > 0 {
		return nil, errors.New("private files exist without an inventory, restore the matching inventory first")
	}
	count, err := strconv.Atoi(cmp.Or(os.Getenv("PROPELLER_PROPLET_COUNT"), "1"))
	if err != nil || count < 1 {
		return nil, errors.New("PROPELLER_PROPLET_COUNT must be a positive integer")
	}
	d := &inventory{Version: 2, Deployment: uuid.NewString(), TenantID: o.tenantID, ChannelName: cmp.Or(os.Getenv("PROPELLER_CHANNEL_NAME"), "propeller")}
	if d.TenantID == "" {
		d.TenantID = uuid.NewString()
		d.TenantName = cmp.Or(os.Getenv("PROPELLER_TENANT_NAME"), "propeller-"+d.Deployment)
	} else if uuid.Validate(d.TenantID) != nil {
		return nil, errors.New("invalid tenant UUID")
	}
	d.add(manager, os.Getenv("PROPELLER_MANAGER_ENTITY_NAME"))
	d.ensureProplets(count)
	if o.withCoordinator {
		d.add("coordinator", "")
	}
	if !o.withoutProxy {
		d.ensureProxy()
	}

	return d, nil
}

func (o *provisionOptions) plan(d *inventory, command string, args []string) error {
	if command == addProxyCommand || command == addPropletsCommand {
		// Additions must never complete a different operator's pending
		// credential change as a side effect of adding another slot.
		if d.ChannelID == "" {
			return errors.New("deployment incomplete, resume with provision first")
		}
		for _, c := range d.Components {
			if c.Phase == rotate || c.Phase == revoke {
				return errors.New("credential change pending, resume with provision first")
			}
		}
	}
	switch command {
	case provision:
		if o.retryIssuance != "" {
			c := d.find(o.retryIssuance)
			if c == nil || (c.Phase != pending && c.Phase != rotate) || c.IssueHash == "" {
				return errors.New("slot has no outstanding key request")
			}
		}
		if o.tenantID != "" && o.tenantID != d.TenantID {
			return errors.New("inventory belongs to a different tenant")
		}
	case addProxyCommand:
		d.ensureProxy()
	case addPropletsCommand:
		if o.total < 1 {
			return errors.New("supply --total with the desired positive proplet count")
		}
		d.ensureProplets(o.total)
	case rotate, revoke:
		return d.planCredentialChange(command, args[0])
	}

	return nil
}

func (d *inventory) planCredentialChange(command, label string) error {
	c := d.find(label)
	if c == nil {
		return errors.New("component absent from inventory")
	}
	if c.Phase == command || (c.Phase == revoked && command == revoke) {
		return nil
	}
	// Withdrawing access can interrupt a rotation. Let the operator
	// retire both journaled keys without restoring the channel grant.
	if c.Phase != ready && (command != revoke || c.Phase != rotate) {
		return errors.New("component revoked or change pending, resume with provision")
	}
	c.Phase = command

	return nil
}

func (d *inventory) apply(ctx context.Context, s *atomsdk.Session, file, command string, args []string, retryIssuance string) error {
	create := d.ChannelID == "" && d.TenantName != ""
	if err := s.EnsureTenant(ctx, d.TenantID, d.TenantName, create); err != nil {
		return err
	}
	channel, err := s.EnsureChannel(ctx, d.TenantID, d.Deployment, d.ChannelName, d.ChannelID)
	if err != nil {
		return err
	}
	if d.ChannelID == "" {
		d.ChannelID = channel
		if err := d.save(file); err != nil {
			return err
		}
	}
	for _, c := range d.selected(command, args, retryIssuance) {
		if err := d.syncComponent(ctx, s, file, c, retryIssuance == c.Label); err != nil {
			return fmt.Errorf("%s: %w", c.Label, err)
		}
		if err := d.save(file); err != nil {
			return err
		}
	}

	return nil
}

func (d *inventory) selected(command string, args []string, retryIssuance string) []*component {
	var slots []*component
	// Resume pending operations without revisiting the entire ready prefix.
	// A clean inventory still supports full verification and file restoration.
	resuming := slices.ContainsFunc(d.Components, func(c component) bool {
		return c.Phase == pending || c.Phase == rotate || c.Phase == revoke
	})
	for i := range d.Components {
		c := &d.Components[i]
		if (len(args) > 0 && args[0] != c.Label) || (retryIssuance != "" && retryIssuance != c.Label) {
			continue
		}
		if c.Phase == ready && (resuming || command != provision) {
			continue
		}
		if c.Phase == revoked && command != revoke {
			continue
		}
		slots = append(slots, c)
	}

	return slots
}
