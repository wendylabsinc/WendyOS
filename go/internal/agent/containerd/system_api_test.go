package containerd

import (
	"reflect"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

func TestAppSystemAPIOwnersFromLabelsRestoresEntitledMultiServiceContainers(t *testing.T) {
	notifications := []appconfig.Entitlement{{Type: appconfig.EntitlementNotifications}}
	labels := []map[string]string{
		wendyLabels("com.example.app", "api", "1", nil, notifications, "", nil),
		wendyLabels("com.example.app", "worker", "1", nil, notifications, "", nil),
		wendyLabels("com.example.lte", "", "1", nil, []appconfig.Entitlement{{Type: appconfig.EntitlementLTEModem}}, "", nil),
		wendyLabels("com.example.other", "", "1", nil, nil, "", nil),
		{
			labelKeyAppID: "../tampered",
			appconfig.EntitlementAnnotationKeyPrefix + appconfig.EntitlementNotifications: "",
		},
	}

	got := appSystemAPIOwnersFromLabels(labels, make([]string, len(labels)), make([]error, len(labels)))
	want := []appSystemAPIOwner{
		{appID: "com.example.app", serviceName: "api", capabilities: []string{"notifications"}},
		{appID: "com.example.app", serviceName: "worker", capabilities: []string{"notifications"}},
		{appID: "com.example.lte", capabilities: []string{"lte-modem"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("owners = %+v, want %+v", got, want)
	}
}
