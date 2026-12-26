package singleton

import (
	"fmt"
	"strings"

	"github.com/jinzhu/copier"

	"github.com/nezhahq/nezha/model"
)

func copyServerForNotification(server *model.Server) *model.Server {
	if server == nil {
		return nil
	}
	var curServer model.Server
	copier.Copy(&curServer, server)
	return &curServer
}

func serverExtForNotification(server *model.Server) []*model.Server {
	copied := copyServerForNotification(server)
	if copied == nil {
		return nil
	}
	return []*model.Server{copied}
}

func serviceStatusIcon(stateCode uint8) string {
	switch stateCode {
	case StatusGood:
		return "🟢"
	case StatusLowAvailability:
		return "🟡"
	case StatusDown:
		return "🔴"
	default:
		return "⚪"
	}
}

func FormatAlertNotification(resolved bool, server *model.Server, alertName string) string {
	icon := "🔴"
	status := Localizer.T("Incident")
	if resolved {
		icon = "🟢"
		status = Localizer.T("Resolved")
	}

	header := fmt.Sprintf("%s [%s]", icon, status)
	if alertName != "" {
		header = fmt.Sprintf("%s %s", header, alertName)
	}

	lines := []string{header}
	if server != nil {
		if server.Name != "" {
			lines = append(lines, Localizer.Tf("Server: %s", server.Name))
		}
		if server.GeoIP != nil {
			if rawIP := server.GeoIP.IP.Join(); rawIP != "" {
				if ip := IPDesensitize(rawIP); ip != "" {
					lines = append(lines, Localizer.Tf("IP: %s", ip))
				}
			}
		}
	}
	return strings.Join(lines, "\n")
}

func FormatServiceStateNotification(serviceName string, stateCode uint8, reporterName string, upPercent uint64, hasStats bool, delay float32, probeErr string) string {
	lines := []string{
		fmt.Sprintf("%s [%s] %s", serviceStatusIcon(stateCode), StatusCodeToString(stateCode), serviceName),
	}
	if reporterName != "" {
		lines = append(lines, Localizer.Tf("Reporter: %s", reporterName))
	}
	switch {
	case hasStats && delay > 0:
		lines = append(lines, Localizer.Tf("Availability: %d%% | Latency: %.2f ms", upPercent, delay))
	case hasStats:
		lines = append(lines, Localizer.Tf("Availability: %d%%", upPercent))
	case delay > 0:
		lines = append(lines, Localizer.Tf("Latency: %.2f ms", delay))
	}
	if probeErr != "" {
		lines = append(lines, Localizer.Tf("Error: %s", probeErr))
	}
	return strings.Join(lines, "\n")
}

func FormatServiceLatencyNotification(serviceName, reporterName string, delay, threshold float32, tooHigh bool) string {
	lines := []string{
		fmt.Sprintf("🟡 [%s] %s", Localizer.T("Latency"), serviceName),
	}
	if reporterName != "" {
		lines = append(lines, Localizer.Tf("Reporter: %s", reporterName))
	}
	if tooHigh {
		lines = append(lines, Localizer.Tf("Latency: %.2f ms > %.2f ms", delay, threshold))
	} else {
		lines = append(lines, Localizer.Tf("Latency: %.2f ms < %.2f ms", delay, threshold))
	}
	return strings.Join(lines, "\n")
}

func FormatTLSFetchErrorNotification(serviceName, reporterName, errMsg string) string {
	lines := []string{
		fmt.Sprintf("🔴 [TLS] %s", serviceName),
		Localizer.T("Failed to fetch certificate info"),
	}
	if reporterName != "" {
		lines = append(lines, Localizer.Tf("Reporter: %s", reporterName))
	}
	if errMsg != "" {
		lines = append(lines, Localizer.Tf("Error: %s", errMsg))
	}
	return strings.Join(lines, "\n")
}

func FormatTLSExpiringNotification(serviceName, expiresAt string) string {
	return strings.Join([]string{
		fmt.Sprintf("🟡 [TLS] %s", serviceName),
		Localizer.T("The TLS certificate will expire within seven days"),
		Localizer.Tf("Expires at: %s", expiresAt),
	}, "\n")
}

func FormatTLSChangedNotification(serviceName, oldIssuer, oldExpires, newIssuer, newExpires string) string {
	return strings.Join([]string{
		fmt.Sprintf("🔵 [TLS] %s", serviceName),
		Localizer.T("TLS certificate changed"),
		Localizer.Tf("Old: %s (%s)", oldIssuer, oldExpires),
		Localizer.Tf("New: %s (%s)", newIssuer, newExpires),
	}, "\n")
}

func FormatIPChangedNotification(serverName, oldIP, newIP string) string {
	return strings.Join([]string{
		fmt.Sprintf("🔵 [%s] %s", Localizer.T("IP Changed"), serverName),
		Localizer.Tf("Old IP: %s", oldIP),
		Localizer.Tf("New IP: %s", newIP),
	}, "\n")
}

func FormatTaskResultNotification(success bool, taskName, serverName, result string) string {
	icon := "🔴"
	status := Localizer.T("Scheduled Task Executed Failed")
	if success {
		icon = "🟢"
		status = Localizer.T("Scheduled Task Executed Successfully")
	}
	lines := []string{
		fmt.Sprintf("%s [%s] %s", icon, status, taskName),
	}
	if serverName != "" {
		lines = append(lines, Localizer.Tf("Server: %s", serverName))
	}
	if strings.TrimSpace(result) != "" {
		lines = append(lines, result)
	}
	return strings.Join(lines, "\n")
}

func FormatTaskOfflineNotification(taskName, serverName string) string {
	lines := []string{
		fmt.Sprintf("🔴 [%s] %s", Localizer.T("Task Failed"), taskName),
	}
	if serverName != "" {
		lines = append(lines, Localizer.Tf("Server: %s", serverName))
	}
	lines = append(lines, Localizer.T("Reason: server is offline and cannot execute the task"))
	return strings.Join(lines, "\n")
}
