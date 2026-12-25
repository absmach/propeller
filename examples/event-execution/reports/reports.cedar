permit (principal is Human, action == Action::"create", resource is ReportDefinition)
when { context.platform_roles.contains("atom-admin") };
permit (principal is Human, action == Action::"create", resource is Reading)
when { context.platform_roles.contains("atom-admin") };
permit (principal is Human, action in [Action::"create", Action::"update"], resource is Rights)
when { principal in resource.tenant.controller };
permit (principal is ServiceAccount, action == Action::"check_access", resource is Tenant)
when { principal in resource.checker };

permit (principal is Human, action in [Action::"read", Action::"requestReport", Action::"scheduleReport"],
        resource is ReportDefinition)
when { principal in resource.tenant.requester && principal == resource.owner };
permit (principal is ServiceAccount, action == Action::"read", resource is ReportDefinition)
when { principal in resource.tenant.reader || principal in resource.tenant.runner ||
       principal in resource.tenant.writer || principal in resource.tenant.scheduler ||
       (principal in resource.tenant.meter && resource.rights.dataAllowed) };
permit (principal is Human, action == Action::"create", resource is ReportRequest)
when { principal in resource.tenant.requester && principal == resource.creator &&
       principal == resource.definition.owner && resource.state == "pending" &&
       resource.definition.edition == "energy-v1" };
permit (principal is ServiceAccount, action in [Action::"create", Action::"read"], resource is ScheduledRequest)
when { principal in resource.tenant.writer && resource.creator == resource.definition.owner };
permit (principal is Human, action == Action::"read", resource is ScheduledRequest)
when { principal in resource.tenant.requester && principal == resource.creator };
permit (principal is ServiceAccount, action == Action::"read", resource is ReportRequest)
when { principal in resource.tenant.reader };
permit (principal is Human, action == Action::"read", resource is ReportRequest)
when { principal in resource.tenant.requester && principal == resource.creator };

permit (principal is ServiceAccount, action == Action::"read", resource is Reading)
when { principal in resource.tenant.meter && resource.definition.rights.dataAllowed };
permit (principal is Human, action == Action::"readData", resource is ReportDefinition)
when { principal in resource.tenant.requester && principal == resource.owner && resource.rights.dataAllowed };
permit (principal is ServiceAccount, action == Action::"readData", resource is ReportDefinition)
when { principal in resource.tenant.runner && principal == resource.principal && resource.rights.dataAllowed };
permit (principal is Human, action == Action::"deliver", resource is ReportDefinition)
when { principal in resource.tenant.requester && principal == resource.owner && resource.rights.dataAllowed };
permit (principal is Human, action == Action::"receive", resource is ReportDefinition)
when { principal in resource.tenant.recipient && principal == resource.recipient && resource.rights.mailAllowed };
permit (principal is Human, action == Action::"download", resource is ReportDefinition)
when { ((principal in resource.tenant.requester && principal == resource.owner) ||
        (principal in resource.tenant.recipient && principal == resource.recipient && resource.rights.mailAllowed)) &&
       resource.rights.downloadAllowed && resource.rights.dataAllowed };

permit (principal is ServiceAccount, action in [Action::"read", Action::"create"], resource is Progress)
when { principal in resource.tenant.writer && resource.actor == resource.definition.owner &&
       resource.principal == resource.definition.principal };
permit (principal is Human, action == Action::"read", resource is Progress)
when { principal in resource.tenant.requester && principal == resource.actor };
permit (principal is ServiceAccount, action in [Action::"read", Action::"create"], resource is ReportFile)
when { principal in resource.tenant.writer && resource.definition.rights.dataAllowed };
permit (principal is Human, action == Action::"read", resource is ReportFile)
when { ((principal in resource.tenant.requester && principal == resource.definition.owner) ||
        (principal in resource.tenant.recipient && principal == resource.definition.recipient &&
         resource.definition.rights.mailAllowed)) &&
       resource.definition.rights.dataAllowed && resource.definition.rights.downloadAllowed };
