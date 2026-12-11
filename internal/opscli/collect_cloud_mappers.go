package opscli

import (
	"net"
	"sort"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type cloudComputeInstance struct {
	ID        string
	Name      string
	Hostname  string
	IPAddress string
	OSName    string
	State     string
}

type cloudDatabaseInstance struct {
	ID      string
	Name    string
	Engine  string
	Version string
	Host    string
	Port    int
	Role    string
	State   string
}

type cloudLoadBalancer struct {
	ID        string
	Name      string
	IPAddress string
	DNSName   string
	State     string
}

// mapCloudComputeToRow maps a cloud VM (EC2/ECS/CVM) strictly to a ControlHub
// host CI with only allowlisted profile fields (hostname, ipAddress, osName).
func mapCloudComputeToRow(provider, extSystem, accountLabel, region string, envID uint64, in cloudComputeInstance) (service.IngestionRow, bool) {
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return service.IngestionRow{}, false
	}
	display := strings.TrimSpace(in.Name)
	if display == "" {
		display = id
	}
	hostname := strings.TrimSpace(in.Hostname)
	if hostname == "" {
		hostname = display
	}
	ip := strings.TrimSpace(in.IPAddress)
	if ip != "" && net.ParseIP(ip) == nil {
		ip = ""
	}
	osName := strings.TrimSpace(in.OSName)
	if osName == "" {
		osName = "linux"
	}
	lifecycle, health := classifyCloudResourceStatus(in.State)
	profile := map[string]any{
		"hostname": boundedString(hostname, 255),
		"osName":   boundedString(osName, 255),
	}
	if ip != "" {
		profile["ipAddress"] = boundedString(ip, 64)
	}
	return service.IngestionRow{
		EnvironmentID: envID,
		CIType:        model.ResourceTypeHost,
		Name:          boundedDiscoveryName(provider+"-"+region+"-host-"+id, 200),
		DisplayName:   boundedString(display, 200),
		ExternalIdentifiers: []model.ResourceExternalIdentifier{
			{System: extSystem, Value: boundedString(accountLabel+"/"+region+"/"+id, 240)},
		},
		Profile: profile,
		ObservedValues: map[string]service.ObservedValueInput{
			"displayName":     {Source: cloudCollectorSource, Value: boundedString(display, 200)},
			"lifecycleStatus": {Source: cloudCollectorSource, Value: string(lifecycle)},
			"healthStatus":    {Source: cloudCollectorSource, Value: string(health)},
		},
	}, true
}

// mapCloudDatabaseToRow maps a cloud managed DB/Redis instance strictly to a
// ControlHub database_instance CI with allowlisted profile fields (engine,
// version, host, port, role).
func mapCloudDatabaseToRow(provider, extSystem, accountLabel, region string, envID uint64, in cloudDatabaseInstance) (service.IngestionRow, bool) {
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return service.IngestionRow{}, false
	}
	display := strings.TrimSpace(in.Name)
	if display == "" {
		display = id
	}
	engine := strings.ToLower(strings.TrimSpace(in.Engine))
	if engine == "" {
		engine = "unknown"
	}
	host := strings.TrimSpace(in.Host)
	if host == "" {
		host = id
	}
	port := in.Port
	if port < 1 || port > 65535 {
		port = defaultPortForEngine(engine)
	}
	role := strings.ToLower(strings.TrimSpace(in.Role))
	if role == "" {
		role = "primary"
	}
	lifecycle, health := classifyCloudResourceStatus(in.State)
	profile := map[string]any{
		"engine": boundedString(engine, 64),
		"host":   boundedString(host, 255),
		"port":   port,
		"role":   boundedString(role, 64),
	}
	if ver := strings.TrimSpace(in.Version); ver != "" {
		profile["version"] = boundedString(ver, 64)
	}
	return service.IngestionRow{
		EnvironmentID: envID,
		CIType:        model.ResourceTypeDatabaseInstance,
		Name:          boundedDiscoveryName(provider+"-"+region+"-db-"+id, 200),
		DisplayName:   boundedString(display, 200),
		ExternalIdentifiers: []model.ResourceExternalIdentifier{
			{System: extSystem, Value: boundedString(accountLabel+"/"+region+"/"+id, 240)},
		},
		Profile: profile,
		ObservedValues: map[string]service.ObservedValueInput{
			"displayName":     {Source: cloudCollectorSource, Value: boundedString(display, 200)},
			"lifecycleStatus": {Source: cloudCollectorSource, Value: string(lifecycle)},
			"healthStatus":    {Source: cloudCollectorSource, Value: string(health)},
		},
	}, true
}

// mapCloudLoadBalancerToRow maps a cloud load balancer strictly to a ControlHub
// virtual_ip (when a valid static IP address exists) or domain_name (when
// DNS-only, e.g., AWS ALB/NLB), guaranteeing compliance with validateProfileFields.
func mapCloudLoadBalancerToRow(provider, extSystem, accountLabel, region string, envID uint64, in cloudLoadBalancer) (service.IngestionRow, bool) {
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return service.IngestionRow{}, false
	}
	display := strings.TrimSpace(in.Name)
	if display == "" {
		display = id
	}
	lifecycle, health := classifyCloudResourceStatus(in.State)

	if ip := strings.TrimSpace(in.IPAddress); net.ParseIP(ip) != nil {
		return service.IngestionRow{
			EnvironmentID: envID,
			CIType:        model.ResourceTypeVirtualIP,
			Name:          boundedDiscoveryName(provider+"-"+region+"-vip-"+display, 200),
			DisplayName:   boundedString(display, 200),
			ExternalIdentifiers: []model.ResourceExternalIdentifier{
				{System: extSystem, Value: boundedString(accountLabel+"/"+region+"/"+id, 240)},
			},
			Profile: map[string]any{
				"ipAddress": boundedString(ip, 64),
			},
			ObservedValues: map[string]service.ObservedValueInput{
				"displayName":     {Source: cloudCollectorSource, Value: boundedString(display, 200)},
				"lifecycleStatus": {Source: cloudCollectorSource, Value: string(lifecycle)},
				"healthStatus":    {Source: cloudCollectorSource, Value: string(health)},
			},
		}, true
	}

	fqdn := strings.TrimRight(strings.ToLower(strings.TrimSpace(in.DNSName)), ".")
	if isValidDiscoveryFQDN(fqdn) {
		return service.IngestionRow{
			EnvironmentID: envID,
			CIType:        model.ResourceTypeDomainName,
			Name:          boundedDiscoveryName(provider+"-"+region+"-lb-"+display, 200),
			DisplayName:   boundedString(display, 200),
			ExternalIdentifiers: []model.ResourceExternalIdentifier{
				{System: extSystem, Value: boundedString(accountLabel+"/"+region+"/"+id, 240)},
			},
			Profile: map[string]any{
				"fqdn": boundedString(fqdn, 255),
			},
			ObservedValues: map[string]service.ObservedValueInput{
				"displayName":     {Source: cloudCollectorSource, Value: boundedString(display, 200)},
				"lifecycleStatus": {Source: cloudCollectorSource, Value: string(lifecycle)},
				"healthStatus":    {Source: cloudCollectorSource, Value: string(health)},
			},
		}, true
	}

	return service.IngestionRow{}, false
}

func finalizeCloudRows(rows []service.IngestionRow, maxItems int) ([]service.IngestionRow, bool) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].CIType != rows[j].CIType {
			return rows[i].CIType < rows[j].CIType
		}
		return rows[i].Name < rows[j].Name
	})
	dedup := make([]service.IngestionRow, 0, len(rows))
	seen := make(map[string]struct{}, len(rows))
	for _, r := range rows {
		key := string(r.CIType) + "\x00" + r.Name
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		dedup = append(dedup, r)
	}
	if len(dedup) > maxItems {
		return dedup[:maxItems], true
	}
	return dedup, false
}

func classifyCloudResourceStatus(raw string) (model.LifecycleStatus, model.HealthStatus) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "running", "available", "active", "normal":
		return model.LifecycleStatusRunning, model.HealthStatusHealthy
	case "stopped", "stopping", "inactive":
		return model.LifecycleStatusStopped, model.HealthStatusUnknown
	case "failed", "error", "fault":
		return model.LifecycleStatusDegraded, model.HealthStatusCritical
	case "pending", "creating", "starting", "provisioning", "modifying", "warning":
		return model.LifecycleStatusDegraded, model.HealthStatusWarning
	default:
		return model.LifecycleStatusRunning, model.HealthStatusUnknown
	}
}

func defaultPortForEngine(engine string) int {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "postgres", "postgresql", "aurora-postgresql":
		return 5432
	case "redis":
		return 6379
	case "mongodb", "docdb":
		return 27017
	case "clickhouse":
		return 9000
	case "sqlserver", "mssql":
		return 1433
	default:
		return 3306
	}
}
