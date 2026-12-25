// Only a platform administrator may create tenants in this deployment.
permit (principal is Human, action in [Action::"create_tenant", Action::"manage_platform", Action::"read_platform", Action::"rotate_keys", Action::"check_access", Action::"provision_pki"], resource is Platform)
when { context.platform_roles.contains("atom-admin") };

permit (principal is Human, action in [Action::"read", Action::"update", Action::"delete", Action::"manage_members", Action::"manage_access", Action::"check_access"], resource is Tenant)
when { context.platform_roles.contains("atom-admin") || principal in resource.admin };

permit (principal is Human, action in [Action::"read", Action::"update", Action::"delete", Action::"manage_credentials"], resource is ServiceAccount)
when { context.platform_roles.contains("atom-admin") || (resource has tenant && principal in resource.tenant.admin) };

permit (principal is Human, action in [Action::"read", Action::"manage_credentials"], resource is Human)
when { context.platform_roles.contains("atom-admin") || resource == principal };
