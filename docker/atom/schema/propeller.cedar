permit (principal is Human, action in [Action::"read", Action::"create", Action::"update", Action::"delete"], resource is PropellerChannel)
when { principal in resource.tenant.admin || context.platform_roles.contains("atom-admin") };

permit (principal is ServiceAccount, action in [Action::"publish", Action::"subscribe"], resource is PropellerChannel)
when { principal in resource.tenant.propeller && resource.participants.contains(principal) };
