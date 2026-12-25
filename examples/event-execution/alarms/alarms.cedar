permit (principal is Human, action in [Action::"create", Action::"read"], resource is Telemetry)
when { context.platform_roles.contains("atom-admin") };
permit (principal is Human, action in [Action::"read", Action::"update", Action::"manage_credentials"], resource is Device)
when { context.platform_roles.contains("atom-admin") };

permit (principal is ServiceAccount, action == Action::"check_access", resource is Tenant)
when { principal in resource.checker };
permit (principal is Device, action == Action::"publish", resource is Telemetry)
when { principal in resource.tenant.sensor };
permit (principal is ServiceAccount, action == Action::"subscribe", resource is Telemetry)
when { principal in resource.tenant.consumer };

permit (principal is ServiceAccount, action in [Action::"create", Action::"update", Action::"delete"], resource is Rule)
when { principal in resource.tenant.editor && principal == resource.owner };
forbid (principal, action == Action::"update.owner", resource is Rule);
permit (principal is ServiceAccount, action == Action::"read", resource is Rule)
when { principal in resource.tenant.reader || principal in resource.tenant.runner ||
       principal in resource.tenant.writer || principal in resource.tenant.legacy || principal in resource.tenant.editor };

permit (principal is ServiceAccount, action in [Action::"read", Action::"create"], resource is Alarm)
when { principal in resource.tenant.writer || principal in resource.tenant.legacy };
forbid (principal, action == Action::"create", resource is Alarm)
when { !resource.rule.enabled || resource.rule.version != resource.observed ||
       resource.rule.threshold != resource.threshold || resource.reading <= resource.threshold };
permit (principal is ServiceAccount, action in [Action::"read", Action::"create"], resource is Transition)
when { principal in resource.tenant.writer || principal in resource.tenant.legacy };
permit (principal is ServiceAccount, action in [Action::"read", Action::"create"], resource is Delivery)
when { principal in resource.tenant.writer || principal in resource.tenant.legacy };
forbid (principal, action == Action::"create", resource is Delivery)
when { !resource.approved };

permit (principal is Human, action == Action::"read", resource is Alarm)
when { principal in resource.tenant.responder || principal in resource.tenant.viewer };
permit (principal is Human, action == Action::"read", resource is Acknowledgement)
when { principal in resource.tenant.responder || principal in resource.tenant.viewer };
permit (principal is Human, action == Action::"create", resource is Acknowledgement)
when { principal in resource.tenant.responder && resource.acknowledgedBy == principal &&
       resource.alarm.businessKey == resource.businessKey };

permit (principal is ServiceAccount, action == Action::"read", resource is Alarm)
when { principal in resource.tenant.audit };

permit (principal is ServiceAccount, action == Action::"read", resource is Transition)
when { principal in resource.tenant.audit };

permit (principal is ServiceAccount, action == Action::"read", resource is Delivery)
when { principal in resource.tenant.audit };

permit (principal is ServiceAccount, action == Action::"read", resource is Telemetry)
when { principal in resource.tenant.reader };
