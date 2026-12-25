package authz

import (
	"context"
	"errors"

	"github.com/absmach/propeller/pkg/execution"
)

var _ execution.ScheduleAuthorizer = (*Authority)(nil)

func (a *Authority) AuthorizeSchedule(ctx context.Context, req execution.ScheduleAccess) (err error) {
	// The scheduler records a denied gap only for ErrUnapproved. A
	// credential rejection is definitive, but keep provider failures
	// transient and preserve ErrUnauthorized for HTTP authentication.
	defer func() {
		if errors.Is(err, ErrUnauthorized) {
			err = execution.ErrUnapproved
		}
	}()

	cfg := req.Schedule
	switch req.Operation {
	case execution.PollSchedules:
		_, err = a.AuthorizeService(ctx, Poll, cfg.Tenant, cfg.Tenant)

		return err
	case execution.InspectSchedule:
		return a.Authorize(ctx, InspectSchedule, cfg.Tenant, cfg.ID)
	case execution.ConfigureSchedule:
		if err := a.Authorize(ctx, ConfigureSchedule, cfg.Tenant, cfg.ID); err != nil {
			return err
		}
		if err := a.Authorize(ctx, Edit, cfg.Tenant, cfg.TriggerID); err != nil {
			return err
		}
	case execution.InvokeSchedule:
		if _, err := a.AuthorizeService(ctx, Poll, cfg.Tenant, cfg.Tenant); err != nil {
			return err
		}
	default:
		a.audit(ctx, key{Op: "unknown", ID: cfg.ID}, Identity{Tenant: cfg.Tenant, Subject: cfg.Actor}, cfg.Principal, execution.ErrUnapproved)

		return execution.ErrUnapproved
	}

	k := key{Op: Invoke, ID: cfg.TriggerID}
	if cfg.ID == "" || cfg.Revision < 1 || (req.Operation == execution.InvokeSchedule && req.IntendedAt.IsZero()) {
		a.audit(ctx, k, Identity{Tenant: cfg.Tenant, Subject: cfg.Actor}, cfg.Principal, execution.ErrUnapproved)

		return execution.ErrUnapproved
	}
	_, err = a.execute(ctx, k, execution.Run{
		Tenant: cfg.Tenant, TriggerID: cfg.TriggerID, Actor: cfg.Actor, Principal: cfg.Principal,
	}, "", cfg.ID)

	return err
}
