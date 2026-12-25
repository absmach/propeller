permit (principal is ServiceAccount, action == Action::"check_access", resource is Tenant)
when { principal in resource.checker };
permit (principal is ServiceAccount, action == Action::"read", resource is AppRule)
when { principal in resource.tenant.runner || principal in resource.tenant.writer || principal in resource.tenant.operator };
permit (principal is ServiceAccount, action in [Action::"read", Action::"create"], resource is Alarm)
when { principal in resource.tenant.writer };
permit (principal is ServiceAccount, action in [Action::"read", Action::"create"], resource is AlarmHistory)
when { principal in resource.tenant.writer };
permit (principal is ServiceAccount, action in [Action::"read", Action::"create"], resource is PendingDelivery)
when { principal in resource.tenant.writer };
permit (principal is ServiceAccount, action in [Action::"read", Action::"update"], resource is AppState)
when { principal in resource.tenant.writer };
forbid (principal, action == Action::"create", resource is Alarm)
when { !resource.rule.enabled || resource.rule.version != resource.observed };
forbid (principal, action == Action::"create", resource is PendingDelivery)
when { !resource.approved };

// Fixture administration can seed and change protected state during the test.
permit (principal is Human, action in [Action::"create", Action::"read", Action::"update"], resource is AppRule)
when { context.platform_roles.contains("atom-admin") };
permit (principal is Human, action in [Action::"create", Action::"read", Action::"update"], resource is AppState)
when { context.platform_roles.contains("atom-admin") };
permit (principal is Human, action in [Action::"read", Action::"update"], resource is AlarmHistory)
when { context.platform_roles.contains("atom-admin") };
