package singleton

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/nezhahq/nezha/model"
	"github.com/nezhahq/nezha/pkg/utils"
)

// NotificationServer keeps only template inputs. In particular it must not
// share the live runtime holder: recipients and retries render independently.
func NotificationServer(server *model.Server, snapshot model.RuntimeSnapshot) *model.Server {
	return &model.Server{
		Common: model.Common{ID: server.ID}, Name: server.Name,
		Host: snapshot.Host, State: snapshot.State, GeoIP: snapshot.GeoIP,
	}
}

// NotificationIP applies one visibility decision to both the message and
// its address placeholders, without modifying the Agent's reported address.
func NotificationIP(ip model.IP, plain bool) model.IP {
	if plain {
		return ip
	}
	masked := model.IP{IPv4Addr: utils.IPDesensitize(ip.IPv4Addr), IPv6Addr: utils.IPDesensitize(ip.IPv6Addr)}
	// Short compressed addresses (e.g. ::1) may have no middle groups to mask.
	if ip.IPv6Addr != "" && masked.IPv6Addr == ip.IPv6Addr {
		masked.IPv6Addr = "****"
	}
	return masked
}

func serverExtForNotification(server *model.Server) []*model.Server {
	if server == nil {
		return nil
	}
	copied := NotificationServer(server, server.RuntimeSnapshot())
	if copied.GeoIP != nil {
		copied.GeoIP.IP = NotificationIP(copied.GeoIP.IP, Conf.PlainIPInNotification())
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
	measured, limit := fmt.Sprintf("%.2f", delay), fmt.Sprintf("%.2f", threshold)
	if measured == limit && delay != threshold {
		// Increase precision only where rounding would hide the crossing.
		precise := func(value float32, rounded string) string {
			exact := strconv.FormatFloat(float64(value), 'f', -1, 32)
			if _, fraction, _ := strings.Cut(exact, "."); len(fraction) > 2 {
				return exact
			}
			return rounded
		}
		measured, limit = precise(delay, measured), precise(threshold, limit)
	}
	if tooHigh {
		lines = append(lines, Localizer.Tf("Latency: %s ms > %s ms", measured, limit))
	} else {
		lines = append(lines, Localizer.Tf("Latency: %s ms < %s ms", measured, limit))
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
