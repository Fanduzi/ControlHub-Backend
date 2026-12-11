package opscli

import (
	"context"
	"net"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type k8sListMeta struct {
	Continue string `json:"continue"`
}

type k8sNodeList struct {
	Metadata k8sListMeta `json:"metadata"`
	Items    []k8sNode   `json:"items"`
}

type k8sNode struct {
	Metadata struct {
		Name string `json:"name"`
		UID  string `json:"uid"`
	} `json:"metadata"`
	Status struct {
		Addresses []struct {
			Type    string `json:"type"`
			Address string `json:"address"`
		} `json:"addresses"`
		NodeInfo struct {
			OSImage         string `json:"osImage"`
			OperatingSystem string `json:"operatingSystem"`
		} `json:"nodeInfo"`
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
	} `json:"status"`
}

type k8sWorkloadList struct {
	Metadata k8sListMeta   `json:"metadata"`
	Items    []k8sWorkload `json:"items"`
}

type k8sWorkload struct {
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
		UID       string `json:"uid"`
	} `json:"metadata"`
	Spec struct {
		Replicas *int `json:"replicas"`
	} `json:"spec"`
	Status struct {
		ReadyReplicas int `json:"readyReplicas"`
	} `json:"status"`
}

type k8sServiceList struct {
	Metadata k8sListMeta  `json:"metadata"`
	Items    []k8sService `json:"items"`
}

type k8sService struct {
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
		UID       string `json:"uid"`
	} `json:"metadata"`
	Spec struct {
		ClusterIP string `json:"clusterIP"`
	} `json:"spec"`
	Status struct {
		LoadBalancer struct {
			Ingress []struct {
				IP string `json:"ip"`
			} `json:"ingress"`
		} `json:"loadBalancer"`
	} `json:"status"`
}

type k8sIngressList struct {
	Metadata k8sListMeta  `json:"metadata"`
	Items    []k8sIngress `json:"items"`
}

type k8sIngress struct {
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Spec struct {
		Rules []struct {
			Host string `json:"host"`
		} `json:"rules"`
	} `json:"spec"`
}

func discoverK8sRows(
	ctx context.Context,
	k8s *k8sReadOnlyClient,
	clusterName string,
	envID uint64,
	namespaces []string,
	maxItems int,
) ([]service.IngestionRow, bool, []string, error) {
	var (
		rows      []service.IngestionRow
		truncated bool
		warnings  []string
		seenFQDN  = map[string]struct{}{}
	)

	// 1. Nodes -> host CIs (cluster-scoped; optional if RBAC omits nodes).
	nodeTrunc, nodeWarn, err := listK8sPages(ctx, k8s, "/api/v1/nodes", true, func(cont string) (string, int, error) {
		var list k8sNodeList
		status, err := k8s.getJSON(ctx, "/api/v1/nodes", cont, &list)
		if err != nil {
			return "", status, err
		}
		for _, n := range list.Items {
			if row, ok := mapK8sNodeToRow(clusterName, envID, n); ok {
				rows = append(rows, row)
			}
		}
		return list.Metadata.Continue, status, nil
	})
	if err != nil {
		return nil, false, nil, err
	}
	truncated = truncated || nodeTrunc
	if nodeWarn != "" {
		warnings = append(warnings, nodeWarn)
	}

	nsTargets := namespaces
	if len(nsTargets) == 0 {
		nsTargets = []string{""}
	}
	for _, ns := range nsTargets {
		// 2. Deployments -> service CIs.
		depPath := "/apis/apps/v1/deployments"
		if ns != "" {
			depPath = "/apis/apps/v1/namespaces/" + ns + "/deployments"
		}
		tr, warn, err := listK8sPages(ctx, k8s, depPath, true, func(cont string) (string, int, error) {
			var list k8sWorkloadList
			status, err := k8s.getJSON(ctx, depPath, cont, &list)
			if err != nil {
				return "", status, err
			}
			for _, w := range list.Items {
				if row, ok := mapK8sWorkloadToRow(clusterName, envID, "deployment", "k8s-deploy", w); ok {
					rows = append(rows, row)
				}
			}
			return list.Metadata.Continue, status, nil
		})
		if err != nil {
			return nil, false, nil, err
		}
		truncated = truncated || tr
		if warn != "" {
			warnings = append(warnings, warn)
		}

		// 3. StatefulSets -> service CIs.
		stsPath := "/apis/apps/v1/statefulsets"
		if ns != "" {
			stsPath = "/apis/apps/v1/namespaces/" + ns + "/statefulsets"
		}
		tr, warn, err = listK8sPages(ctx, k8s, stsPath, true, func(cont string) (string, int, error) {
			var list k8sWorkloadList
			status, err := k8s.getJSON(ctx, stsPath, cont, &list)
			if err != nil {
				return "", status, err
			}
			for _, w := range list.Items {
				if row, ok := mapK8sWorkloadToRow(clusterName, envID, "statefulset", "k8s-sts", w); ok {
					rows = append(rows, row)
				}
			}
			return list.Metadata.Continue, status, nil
		})
		if err != nil {
			return nil, false, nil, err
		}
		truncated = truncated || tr
		if warn != "" {
			warnings = append(warnings, warn)
		}

		// 4. Services -> virtual_ip CIs.
		svcPath := "/api/v1/services"
		if ns != "" {
			svcPath = "/api/v1/namespaces/" + ns + "/services"
		}
		tr, warn, err = listK8sPages(ctx, k8s, svcPath, true, func(cont string) (string, int, error) {
			var list k8sServiceList
			status, err := k8s.getJSON(ctx, svcPath, cont, &list)
			if err != nil {
				return "", status, err
			}
			for _, s := range list.Items {
				if row, ok := mapK8sServiceToRow(clusterName, envID, s); ok {
					rows = append(rows, row)
				}
			}
			return list.Metadata.Continue, status, nil
		})
		if err != nil {
			return nil, false, nil, err
		}
		truncated = truncated || tr
		if warn != "" {
			warnings = append(warnings, warn)
		}

		// 5. Ingresses -> domain_name CIs.
		ingPath := "/apis/networking.k8s.io/v1/ingresses"
		if ns != "" {
			ingPath = "/apis/networking.k8s.io/v1/namespaces/" + ns + "/ingresses"
		}
		tr, warn, err = listK8sPages(ctx, k8s, ingPath, true, func(cont string) (string, int, error) {
			var list k8sIngressList
			status, err := k8s.getJSON(ctx, ingPath, cont, &list)
			if err != nil {
				return "", status, err
			}
			for _, ing := range list.Items {
				rows = append(rows, mapK8sIngressToRows(clusterName, envID, ing, seenFQDN)...)
			}
			return list.Metadata.Continue, status, nil
		})
		if err != nil {
			return nil, false, nil, err
		}
		truncated = truncated || tr
		if warn != "" {
			warnings = append(warnings, warn)
		}
	}

	// Deterministic sort + deduplicate by (CIType, Name) and cap at maxItems (<= 500).
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].CIType != rows[j].CIType {
			return rows[i].CIType < rows[j].CIType
		}
		return rows[i].Name < rows[j].Name
	})
	dedup := make([]service.IngestionRow, 0, len(rows))
	seenName := make(map[string]struct{}, len(rows))
	for _, r := range rows {
		key := string(r.CIType) + "\x00" + r.Name
		if _, dup := seenName[key]; dup {
			continue
		}
		seenName[key] = struct{}{}
		dedup = append(dedup, r)
	}
	if len(dedup) > maxItems {
		dedup = dedup[:maxItems]
		truncated = true
	}
	return dedup, truncated, warnings, nil
}

func mapK8sNodeToRow(clusterName string, envID uint64, n k8sNode) (service.IngestionRow, bool) {
	nodeName := strings.TrimSpace(n.Metadata.Name)
	if nodeName == "" {
		return service.IngestionRow{}, false
	}
	hostname := nodeName
	ipAddr := ""
	for _, a := range n.Status.Addresses {
		switch a.Type {
		case "Hostname":
			if strings.TrimSpace(a.Address) != "" {
				hostname = strings.TrimSpace(a.Address)
			}
		case "InternalIP":
			if ipAddr == "" && net.ParseIP(strings.TrimSpace(a.Address)) != nil {
				ipAddr = strings.TrimSpace(a.Address)
			}
		case "ExternalIP":
			if ipAddr == "" && net.ParseIP(strings.TrimSpace(a.Address)) != nil {
				ipAddr = strings.TrimSpace(a.Address)
			}
		}
	}
	osName := strings.TrimSpace(n.Status.NodeInfo.OSImage)
	if osName == "" {
		osName = strings.TrimSpace(n.Status.NodeInfo.OperatingSystem)
	}
	if osName == "" {
		osName = "linux"
	}
	health := model.HealthStatusUnknown
	lifecycle := model.LifecycleStatusRunning
	for _, c := range n.Status.Conditions {
		if c.Type == "Ready" {
			if c.Status == "True" {
				health = model.HealthStatusHealthy
			} else {
				health = model.HealthStatusWarning
				lifecycle = model.LifecycleStatusDegraded
			}
			break
		}
	}
	extVal := clusterName + "/" + nodeName
	if uid := strings.TrimSpace(n.Metadata.UID); uid != "" {
		extVal = clusterName + "/" + uid
	}
	return service.IngestionRow{
		EnvironmentID: envID,
		CIType:        model.ResourceTypeHost,
		Name:          boundedDiscoveryName("k8s-node-"+clusterName+"-"+nodeName, 200),
		DisplayName:   boundedString(nodeName, 200),
		ExternalIdentifiers: []model.ResourceExternalIdentifier{
			{System: "k8s-node", Value: boundedString(extVal, 240)},
		},
		Profile: map[string]any{
			"hostname":  boundedString(hostname, 255),
			"ipAddress": boundedString(ipAddr, 64),
			"osName":    boundedString(osName, 255),
		},
		ObservedValues: map[string]service.ObservedValueInput{
			"displayName":     {Source: k8sCollectorSource, Value: boundedString(nodeName, 200)},
			"lifecycleStatus": {Source: k8sCollectorSource, Value: string(lifecycle)},
			"healthStatus":    {Source: k8sCollectorSource, Value: string(health)},
		},
	}, true
}

func mapK8sWorkloadToRow(clusterName string, envID uint64, kind, namePrefix string, w k8sWorkload) (service.IngestionRow, bool) {
	name := strings.TrimSpace(w.Metadata.Name)
	ns := strings.TrimSpace(w.Metadata.Namespace)
	if name == "" || ns == "" {
		return service.IngestionRow{}, false
	}
	desired := 1
	if w.Spec.Replicas != nil {
		desired = *w.Spec.Replicas
	}
	lifecycle := model.LifecycleStatusRunning
	health := model.HealthStatusHealthy
	switch {
	case desired == 0:
		lifecycle = model.LifecycleStatusStopped
		health = model.HealthStatusUnknown
	case w.Status.ReadyReplicas <= 0:
		lifecycle = model.LifecycleStatusDegraded
		health = model.HealthStatusCritical
	case w.Status.ReadyReplicas < desired:
		lifecycle = model.LifecycleStatusDegraded
		health = model.HealthStatusWarning
	}
	display := ns + "/" + name
	return service.IngestionRow{
		EnvironmentID: envID,
		CIType:        model.ResourceTypeService,
		Name:          boundedDiscoveryName(namePrefix+"-"+clusterName+"-"+ns+"-"+name, 200),
		DisplayName:   boundedString(display, 200),
		ExternalIdentifiers: []model.ResourceExternalIdentifier{
			{System: "k8s-" + kind, Value: boundedString(clusterName+"/"+ns+"/"+name, 240)},
		},
		Profile: map[string]any{
			"systemName": boundedString(ns, 255),
			"runtimeEnv": "kubernetes",
		},
		ObservedValues: map[string]service.ObservedValueInput{
			"displayName":     {Source: k8sCollectorSource, Value: boundedString(display, 200)},
			"lifecycleStatus": {Source: k8sCollectorSource, Value: string(lifecycle)},
			"healthStatus":    {Source: k8sCollectorSource, Value: string(health)},
		},
	}, true
}

func mapK8sServiceToRow(clusterName string, envID uint64, s k8sService) (service.IngestionRow, bool) {
	name := strings.TrimSpace(s.Metadata.Name)
	ns := strings.TrimSpace(s.Metadata.Namespace)
	if name == "" || ns == "" {
		return service.IngestionRow{}, false
	}
	ipAddr := ""
	for _, ing := range s.Status.LoadBalancer.Ingress {
		if candidate := strings.TrimSpace(ing.IP); net.ParseIP(candidate) != nil {
			ipAddr = candidate
			break
		}
	}
	if ipAddr == "" {
		candidate := strings.TrimSpace(s.Spec.ClusterIP)
		if candidate != "" && !strings.EqualFold(candidate, "None") && net.ParseIP(candidate) != nil {
			ipAddr = candidate
		}
	}
	if ipAddr == "" {
		return service.IngestionRow{}, false
	}
	display := ns + "/" + name
	return service.IngestionRow{
		EnvironmentID: envID,
		CIType:        model.ResourceTypeVirtualIP,
		Name:          boundedDiscoveryName("k8s-svc-"+clusterName+"-"+ns+"-"+name, 200),
		DisplayName:   boundedString(display, 200),
		ExternalIdentifiers: []model.ResourceExternalIdentifier{
			{System: "k8s-service", Value: boundedString(clusterName+"/"+ns+"/"+name, 240)},
		},
		Profile: map[string]any{
			"ipAddress": boundedString(ipAddr, 64),
		},
		ObservedValues: map[string]service.ObservedValueInput{
			"displayName":     {Source: k8sCollectorSource, Value: boundedString(display, 200)},
			"lifecycleStatus": {Source: k8sCollectorSource, Value: string(model.LifecycleStatusRunning)},
		},
	}, true
}

func mapK8sIngressToRows(clusterName string, envID uint64, ing k8sIngress, seenFQDN map[string]struct{}) []service.IngestionRow {
	var out []service.IngestionRow
	for _, rule := range ing.Spec.Rules {
		fqdn := strings.TrimRight(strings.ToLower(strings.TrimSpace(rule.Host)), ".")
		if !isValidDiscoveryFQDN(fqdn) {
			continue
		}
		if _, dup := seenFQDN[fqdn]; dup {
			continue
		}
		seenFQDN[fqdn] = struct{}{}
		out = append(out, service.IngestionRow{
			EnvironmentID: envID,
			CIType:        model.ResourceTypeDomainName,
			Name:          boundedDiscoveryName("k8s-ing-"+clusterName+"-"+fqdn, 200),
			DisplayName:   boundedString(fqdn, 200),
			ExternalIdentifiers: []model.ResourceExternalIdentifier{
				{System: "k8s-ingress", Value: boundedString(clusterName+"/"+fqdn, 240)},
			},
			Profile: map[string]any{
				"fqdn": fqdn,
			},
			ObservedValues: map[string]service.ObservedValueInput{
				"displayName":     {Source: k8sCollectorSource, Value: boundedString(fqdn, 200)},
				"lifecycleStatus": {Source: k8sCollectorSource, Value: string(model.LifecycleStatusRunning)},
			},
		})
	}
	return out
}

func isValidDiscoveryFQDN(fqdn string) bool {
	if fqdn == "" || len(fqdn) > 255 || !strings.Contains(fqdn, ".") || net.ParseIP(fqdn) != nil {
		return false
	}
	for _, label := range strings.Split(fqdn, ".") {
		if !model.K8sDNSLabelRegexp.MatchString(label) {
			return false
		}
	}
	return true
}

func boundedDiscoveryName(raw string, maxLen int) string {
	clean := sanitizeDiscoveryToken(raw, maxLen)
	if clean == "" {
		return "discovered-ci"
	}
	return clean
}

func boundedString(raw string, maxLen int) string {
	trimmed := strings.TrimSpace(raw)
	if maxLen <= 0 {
		return ""
	}
	if len(trimmed) <= maxLen {
		return trimmed
	}
	end := 0
	for i, r := range trimmed {
		next := i + utf8.RuneLen(r)
		if next > maxLen {
			break
		}
		end = next
	}
	return trimmed[:end]
}
