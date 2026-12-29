//! Rust counterparts of arm.Providers() resource declarations. Keep the Go
//! order within each provider: the console uses it to populate its menus.
//! Schema members, HTTP bindings and pagination come from the SDK models.
use super::TENANT;
use serde_json::{Value, json};

#[derive(Default)]
pub(super) struct Resource {
    pub name: String,
    pub title: String,
    pub limit: u32,
    pub global_name: bool,
    pub no_form: bool,
    pub global: bool,
    pub form: &'static [&'static str],
    pub defaults: Value,
    pub references: Vec<String>,
}
impl Resource {
    fn new(name: &str, title: &str, limit: u32) -> Self {
        Self {
            name: name.into(),
            title: title.into(),
            limit,
            ..Self::default()
        }
    }
    fn form(mut self, fields: &'static [&'static str]) -> Self {
        self.form = fields;
        self
    }
    fn defaults(mut self, defaults: Value) -> Self {
        self.defaults = defaults;
        self
    }
    fn references(mut self, refs: &[(&str, &[&str])]) -> Self {
        self.references = refs
            .iter()
            .map(|(p, types)| format!("{p} -> {}", types.join(" or ")))
            .collect();
        self
    }
    fn global(mut self) -> Self {
        self.global = true;
        self
    }
    fn global_name(mut self) -> Self {
        self.global_name = true;
        self
    }
    fn no_form(mut self) -> Self {
        self.no_form = true;
        self
    }
}
pub(super) fn resources(model: &str) -> Vec<Resource> {
    let mut types = match model {
        "Microsoft.AppConfiguration" => vec![
            Resource::new("configurationStores", "App Configuration stores", 10)
                .global_name()
                .form(&["sku.name", "properties.disableLocalAuth"])
                .defaults(json!({"sku.name": "Standard"})),
        ],
        "Microsoft.ContainerRegistry" => vec![
            Resource::new("registries", "Container registries", 10)
                .global_name()
                .form(&["sku.name", "properties.adminUserEnabled"])
                .defaults(json!({"sku.name": "Basic"})),
        ],
        "Microsoft.DocumentDB" => vec![
            Resource::new("databaseAccounts", "Azure Cosmos DB accounts", 10)
                .global_name()
                .form(&["kind", "properties.databaseAccountOfferType", "properties.consistencyPolicy.defaultConsistencyLevel"])
                .defaults(json!({"kind": "GlobalDocumentDB", "properties.consistencyPolicy.defaultConsistencyLevel": "Session", "properties.databaseAccountOfferType": "Standard", "properties.locations": "$location-list"}))
                .references(&[
                    ("properties.virtualNetworkRules[].id", &["Microsoft.Network/virtualNetworks/subnets"]),
                ]),
        ],
        "Microsoft.EventHub" => vec![
            Resource::new("namespaces", "Event Hubs namespaces", 10)
                .global_name()
                .form(&["sku.name"])
                .defaults(json!({"sku.name": "Standard"})),
            Resource::new("namespaces/eventhubs", "Event hubs", 40)
                .form(&["properties.partitionCount", "properties.messageRetentionInDays"])
                .defaults(json!({"properties.messageRetentionInDays": 1, "properties.partitionCount": 2})),
        ],
        "Microsoft.KeyVault" => vec![
            Resource::new("vaults", "Key vaults", 25)
                .global_name()
                .form(&["properties.tenantId", "properties.sku.family", "properties.sku.name", "properties.enableRbacAuthorization"])
                .defaults(json!({"properties.sku.family": "A", "properties.sku.name": "standard", "properties.tenantId": TENANT}))
                .references(&[
                    ("properties.networkAcls.virtualNetworkRules[].id", &["Microsoft.Network/virtualNetworks/subnets"]),
                ]),
        ],
        "Microsoft.ManagedIdentity" => vec![
            Resource::new("userAssignedIdentities", "User-assigned managed identities", 50)
                .form(&["properties.isolationScope"]),
        ],
        "Microsoft.Network" => vec![
            Resource::new("virtualNetworks", "Virtual networks", 50)
                .form(&["properties.addressSpace.addressPrefixes"])
                .defaults(json!({"properties.addressSpace.addressPrefixes": ["10.0.0.0/16"]}))
                .references(&[
                    ("properties.ddosProtectionPlan.id", &["Microsoft.Network/ddosProtectionPlans"]),
                ]),
            Resource::new("virtualNetworks/subnets", "Subnets", 50)
                .form(&["properties.addressPrefix"])
                .defaults(json!({"properties.addressPrefix": "10.0.0.0/24"}))
                .references(&[
                    ("properties.networkSecurityGroup.id", &["Microsoft.Network/networkSecurityGroups"]),
                    ("properties.natGateway.id", &["Microsoft.Network/natGateways"]),
                ]),
            Resource::new("networkSecurityGroups", "Network security groups", 50),
            Resource::new("publicIPAddresses", "Public IP addresses", 50)
                .form(&["sku.name", "properties.publicIPAllocationMethod", "properties.publicIPAddressVersion"])
                .defaults(json!({"properties.publicIPAllocationMethod": "Static", "sku.name": "Standard"}))
                .references(&[
                    ("properties.ddosSettings.ddosProtectionPlan.id", &["Microsoft.Network/ddosProtectionPlans"]),
                ]),
            Resource::new("loadBalancers", "Load balancers", 50)
                .references(&[
                    ("properties.frontendIPConfigurations[].properties.publicIPAddress.id", &["Microsoft.Network/publicIPAddresses"]),
                    ("properties.frontendIPConfigurations[].properties.subnet.id", &["Microsoft.Network/virtualNetworks/subnets"]),
                    ("properties.backendAddressPools[].properties.virtualNetwork.id", &["Microsoft.Network/virtualNetworks"]),
                    ("properties.backendAddressPools[].properties.loadBalancerBackendAddresses[].properties.virtualNetwork.id", &["Microsoft.Network/virtualNetworks"]),
                    ("properties.backendAddressPools[].properties.loadBalancerBackendAddresses[].properties.subnet.id", &["Microsoft.Network/virtualNetworks/subnets"]),
                ]),
            Resource::new("loadBalancers/frontendIPConfigurations", "Load balancer frontends", 50),
            Resource::new("loadBalancers/backendAddressPools", "Load balancer backend pools", 50),
            Resource::new("loadBalancers/loadBalancingRules", "Load balancing rules", 50),
            Resource::new("loadBalancers/probes", "Load balancer health probes", 50),
            Resource::new("loadBalancers/outboundRules", "Load balancer outbound rules", 50),
            Resource::new("loadBalancers/inboundNatRules", "Load balancer inbound NAT rules", 50)
                .form(&["properties.frontendIPConfiguration.id", "properties.protocol", "properties.frontendPort", "properties.backendPort"]),
            Resource::new("natGateways", "NAT gateways", 50)
                .form(&["properties.idleTimeoutInMinutes"])
                .defaults(json!({"properties.idleTimeoutInMinutes": 4}))
                .references(&[
                    ("properties.publicIpAddresses[].id", &["Microsoft.Network/publicIPAddresses"]),
                ]),
            Resource::new("applicationGateways", "Application gateways", 50)
                .no_form()
                .references(&[
                    ("properties.gatewayIPConfigurations[].properties.subnet.id", &["Microsoft.Network/virtualNetworks/subnets"]),
                    ("properties.frontendIPConfigurations[].properties.subnet.id", &["Microsoft.Network/virtualNetworks/subnets"]),
                    ("properties.frontendIPConfigurations[].properties.publicIPAddress.id", &["Microsoft.Network/publicIPAddresses"]),
                    ("properties.firewallPolicy.id", &["Microsoft.Network/ApplicationGatewayWebApplicationFirewallPolicies"]),
                    ("properties.httpListeners[].properties.firewallPolicy.id", &["Microsoft.Network/ApplicationGatewayWebApplicationFirewallPolicies"]),
                    ("properties.urlPathMaps[].properties.pathRules[].properties.firewallPolicy.id", &["Microsoft.Network/ApplicationGatewayWebApplicationFirewallPolicies"]),
                ]),
            Resource::new("ApplicationGatewayWebApplicationFirewallPolicies", "WAF policies", 50)
                .defaults(json!({"properties.managedRules.managedRuleSets": [{"ruleSetType": "OWASP", "ruleSetVersion": "3.2"}]})),
            Resource::new("azureFirewalls", "Firewalls", 50)
                .references(&[
                    ("properties.ipConfigurations[].properties.subnet.id", &["Microsoft.Network/virtualNetworks/subnets"]),
                    ("properties.ipConfigurations[].properties.publicIPAddress.id", &["Microsoft.Network/publicIPAddresses"]),
                    ("properties.managementIpConfiguration.properties.subnet.id", &["Microsoft.Network/virtualNetworks/subnets"]),
                    ("properties.managementIpConfiguration.properties.publicIPAddress.id", &["Microsoft.Network/publicIPAddresses"]),
                    ("properties.firewallPolicy.id", &["Microsoft.Network/firewallPolicies"]),
                ]),
            Resource::new("firewallPolicies", "Firewall policies", 50)
                .form(&["properties.sku.tier", "properties.threatIntelMode"])
                .defaults(json!({"properties.sku.tier": "Standard", "properties.threatIntelMode": "Alert"}))
                .references(&[
                    ("properties.basePolicy.id", &["Microsoft.Network/firewallPolicies"]),
                ]),
            Resource::new("firewallPolicies/ruleCollectionGroups", "Rule collection groups", 50)
                .form(&["properties.priority"])
                .defaults(json!({"properties.priority": 1000}))
                .references(&[
                    ("properties.ruleCollections[].rules[].sourceIpGroups[]", &["Microsoft.Network/ipGroups"]),
                    ("properties.ruleCollections[].rules[].destinationIpGroups[]", &["Microsoft.Network/ipGroups"]),
                ]),
            Resource::new("ipGroups", "IP groups", 50)
                .form(&["properties.ipAddresses"])
                .defaults(json!({"properties.ipAddresses": ["10.0.0.0/24"]})),
            Resource::new("ddosProtectionPlans", "DDoS protection plans", 50),
            Resource::new("privateEndpoints", "Private endpoints", 50)
                .no_form()
                .references(&[
                    ("properties.subnet.id", &["Microsoft.Network/virtualNetworks/subnets"]),
                    ("properties.privateLinkServiceConnections[].properties.privateLinkServiceId", &[
                        "Microsoft.Network/privateLinkServices",
                        "Microsoft.AppConfiguration/configurationStores",
                        "Microsoft.ContainerRegistry/registries",
                        "Microsoft.DocumentDB/databaseAccounts",
                        "Microsoft.EventHub/namespaces",
                        "Microsoft.KeyVault/vaults",
                        "Microsoft.ServiceBus/namespaces",
                        "Microsoft.Storage/storageAccounts",
                    ]),
                    ("properties.manualPrivateLinkServiceConnections[].properties.privateLinkServiceId", &["Microsoft.Network/privateLinkServices"]),
                ]),
            Resource::new("privateEndpoints/privateDnsZoneGroups", "Private DNS zone groups", 2)
                .no_form()
                .references(&[
                    ("properties.privateDnsZoneConfigs[].properties.privateDnsZoneId", &["Microsoft.Network/privateDnsZones"]),
                ]),
            Resource::new("privateLinkServices", "Private link services", 50)
                .no_form()
                .references(&[
                    ("properties.loadBalancerFrontendIpConfigurations[].id", &["Microsoft.Network/loadBalancers/frontendIPConfigurations"]),
                    ("properties.ipConfigurations[].properties.subnet.id", &["Microsoft.Network/virtualNetworks/subnets"]),
                ]),
            Resource::new("privateLinkServices/privateEndpointConnections", "Private endpoint connections", 50)
                .form(&["properties.privateLinkServiceConnectionState.status", "properties.privateLinkServiceConnectionState.description"])
                .references(&[
                    ("properties.privateEndpoint.id", &["Microsoft.Network/privateEndpoints"]),
                ]),
            Resource::new("bastionHosts", "Bastion hosts", 50)
                .no_form()
                .references(&[
                    ("properties.ipConfigurations[].properties.subnet.id", &["Microsoft.Network/virtualNetworks/subnets"]),
                    ("properties.ipConfigurations[].properties.publicIPAddress.id", &["Microsoft.Network/publicIPAddresses"]),
                    ("properties.virtualNetwork.id", &["Microsoft.Network/virtualNetworks"]),
                ]),
            Resource::new("virtualNetworkGateways", "VPN gateways", 50)
                .no_form()
                .references(&[
                    ("properties.ipConfigurations[].properties.subnet.id", &["Microsoft.Network/virtualNetworks/subnets"]),
                    ("properties.ipConfigurations[].properties.publicIPAddress.id", &["Microsoft.Network/publicIPAddresses"]),
                    ("properties.gatewayDefaultSite.id", &["Microsoft.Network/localNetworkGateways"]),
                ]),
            Resource::new("localNetworkGateways", "Local network gateways", 50)
                .form(&["properties.gatewayIpAddress", "properties.localNetworkAddressSpace.addressPrefixes"])
                .defaults(json!({"properties.gatewayIpAddress": "192.0.2.1", "properties.localNetworkAddressSpace.addressPrefixes": ["192.168.0.0/24"]})),
            Resource::new("connections", "VPN connections", 50)
                .no_form()
                .references(&[
                    ("properties.virtualNetworkGateway1.id", &["Microsoft.Network/virtualNetworkGateways"]),
                    ("properties.virtualNetworkGateway2.id", &["Microsoft.Network/virtualNetworkGateways"]),
                    ("properties.localNetworkGateway2.id", &["Microsoft.Network/localNetworkGateways"]),
                ]),
        ],
        "Microsoft.Network.dns" => vec![
            Resource::new("dnsZones", "DNS zones", 50)
                .global()
                .form(&["location"])
                .defaults(json!({"location": "global"})),
        ],
        "Microsoft.Network.privateDns" => vec![
            Resource::new("privateDnsZones", "Private DNS zones", 50)
                .global()
                .form(&["location"])
                .defaults(json!({"location": "global"})),
            Resource::new("privateDnsZones/virtualNetworkLinks", "Virtual network links", 100)
                .global()
                .form(&["location", "properties.virtualNetwork.id"])
                .defaults(json!({"location": "global"}))
                .references(&[
                    ("properties.virtualNetwork.id", &["Microsoft.Network/virtualNetworks"]),
                ]),
        ],
        "Microsoft.OperationalInsights" => vec![
            Resource::new("workspaces", "Log Analytics workspaces", 10)
                .form(&["properties.sku.name", "properties.retentionInDays"])
                .defaults(json!({"properties.retentionInDays": 30, "properties.sku.name": "PerGB2018"})),
        ],
        "Microsoft.Resources" => vec![
            Resource::new("resourceGroups", "Resource groups", 100),
        ],
        "Microsoft.ServiceBus" => vec![
            Resource::new("namespaces", "Service Bus namespaces", 10)
                .global_name()
                .form(&["sku.name"])
                .defaults(json!({"sku.name": "Standard"})),
            Resource::new("namespaces/queues", "Queues", 100)
                .form(&["properties.maxDeliveryCount", "properties.requiresSession"])
                .defaults(json!({"properties.maxDeliveryCount": 10})),
        ],
        "Microsoft.Storage" => vec![
            Resource::new("storageAccounts", "Storage accounts", 25)
                .form(&["sku.name", "kind"])
                .defaults(json!({"kind": "StorageV2", "sku.name": "Standard_LRS"})),
            Resource::new("storageAccounts/blobServices", "Blob services", 1),
            Resource::new("storageAccounts/queueServices", "Queue services", 1),
            Resource::new("storageAccounts/blobServices/containers", "Blob containers", 1000),
            Resource::new("storageAccounts/queueServices/queues", "Storage queues", 1000),
        ],
        "Microsoft.Web" => vec![
            Resource::new("serverfarms", "App Service plans", 20)
                .form(&["sku.name", "kind", "properties.reserved"])
                .defaults(json!({"kind": "linux", "properties.reserved": true, "sku.name": "B1"})),
        ],
        "Microsoft.Resources.deployments" => Vec::new(),
        _ => panic!("missing ARM resource declarations for {model}"),
    };
    let private = model == "Microsoft.Network.privateDns";
    if private || model == "Microsoft.Network.dns" {
        let (zone, ttl, form, cname): (_, _, &'static [&'static str], &'static [&'static str]) =
            if private {
                (
                    "privateDnsZones",
                    "properties.ttl",
                    &["properties.ttl"],
                    &["properties.ttl", "properties.cnameRecord.cname"],
                )
            } else {
                (
                    "dnsZones",
                    "properties.TTL",
                    &["properties.TTL"],
                    &["properties.TTL", "properties.CNAMERecord.cname"],
                )
            };
        for kind in [
            "A", "AAAA", "CAA", "CNAME", "MX", "NS", "PTR", "SOA", "SRV", "TXT",
        ] {
            if private && matches!(kind, "CAA" | "NS") {
                continue;
            }
            types.push(
                Resource::new(
                    &format!("{zone}/{kind}"),
                    &format!("{kind} record sets"),
                    500,
                )
                .form(if kind == "CNAME" { cname } else { form })
                .defaults(json!({(ttl):3600})),
            );
        }
    }
    types
}
