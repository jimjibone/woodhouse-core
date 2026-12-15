package auth

import (
	"slices"
	"strings"
	"testing"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"google.golang.org/grpc"
)

// registeredMethods registers the real services on a real server and derives
// the method list exactly as main.go does, so this covers the derivation as
// well as the policy tables. The service implementations are nil because only
// the descriptors are read.
func registeredMethods(t *testing.T) []string {
	t.Helper()

	server := grpc.NewServer()
	clientsapi.RegisterAuthServiceServer(server, nil)
	clientsapi.RegisterClientServiceServer(server, nil)
	clientsapi.RegisterUserServiceServer(server, nil)
	clientsapi.RegisterUserAuthServiceServer(server, nil)
	clientsapi.RegisterSystemServiceServer(server, nil)
	clientsapi.RegisterHistoryServiceServer(server, nil)
	clientsapi.RegisterClientInstallServiceServer(server, nil)

	var methods []string
	for name, info := range server.GetServiceInfo() {
		for _, method := range info.Methods {
			methods = append(methods, "/"+name+"/"+method.Name)
		}
	}
	if len(methods) == 0 {
		t.Fatal("no methods registered")
	}
	return methods
}

func TestVerifyPolicyCoverage_MatchesRegisteredMethods(t *testing.T) {
	if err := VerifyPolicyCoverage(registeredMethods(t)); err != nil {
		t.Fatalf("policy does not match the registered API: %v", err)
	}
}

func TestVerifyPolicyCoverage_StalePolicyEntry(t *testing.T) {
	// Drop a method the role policy still names — the shape BlockClient and
	// UnblockClient were left in after the feature was removed.
	removed := "/woodhouse.api.v2.clients.UserService/UnpairClient"
	methods := slices.DeleteFunc(registeredMethods(t), func(method string) bool {
		return method == removed
	})

	err := VerifyPolicyCoverage(methods)
	if err == nil {
		t.Fatal("expected an error for a policy entry naming an unregistered method")
	}
	if !strings.Contains(err.Error(), removed) {
		t.Errorf("error %q does not mention the stale method %q", err, removed)
	}
}

func TestVerifyPolicyCoverage_StaleNoAuthEntry(t *testing.T) {
	removed := "/woodhouse.api.v2.clients.AuthService/Ping"
	methods := slices.DeleteFunc(registeredMethods(t), func(method string) bool {
		return method == removed
	})

	err := VerifyPolicyCoverage(methods)
	if err == nil {
		t.Fatal("expected an error for an allowlist entry naming an unregistered method")
	}
	if !strings.Contains(err.Error(), removed) {
		t.Errorf("error %q does not mention the stale method %q", err, removed)
	}
}

func TestVerifyPolicyCoverage_UserMethodWithoutPolicy(t *testing.T) {
	// A newly added UserService RPC that nobody wrote a policy for. Every role
	// is denied by IsUserAuthorised's fail-closed default, so without this
	// check the RPC just quietly never works.
	added := "/woodhouse.api.v2.clients.UserService/SomeNewMethod"
	methods := append(registeredMethods(t), added)

	err := VerifyPolicyCoverage(methods)
	if err == nil {
		t.Fatal("expected an error for a registered user method with no policy")
	}
	if !strings.Contains(err.Error(), added) {
		t.Errorf("error %q does not mention the unpoliced method %q", err, added)
	}
}

func TestVerifyPolicyCoverage_IgnoresNonUserMethods(t *testing.T) {
	// Client and auth RPCs are not role-gated, so they need no policy entry.
	methods := append(registeredMethods(t), "/woodhouse.api.v2.clients.ClientService/SomeNewMethod")

	if err := VerifyPolicyCoverage(methods); err != nil {
		t.Fatalf("non-user methods should not require a role policy: %v", err)
	}
}

func TestRequiresAuth(t *testing.T) {
	for _, method := range noAuthMethods {
		if RequiresAuth(method) {
			t.Errorf("%q should not require auth", method)
		}
	}
	for _, method := range []string{
		"/woodhouse.api.v2.clients.UserService/GetClients",
		"/woodhouse.api.v2.clients.ClientService/StatusStream",
		"/woodhouse.api.v2.clients.UserService/UnknownMethod",
	} {
		if !RequiresAuth(method) {
			t.Errorf("%q should require auth", method)
		}
	}
}

func TestSettingsAuthorisation(t *testing.T) {
	const (
		get    = "/woodhouse.api.v2.clients.UserService/GetSettings"
		update = "/woodhouse.api.v2.clients.UserService/UpdateSettings"
	)

	// Reading the instance name is what names the server in the UI, so every
	// signed-in role needs it. Changing it is an admin action.
	for _, test := range []struct {
		method string
		role   Role
		want   bool
	}{
		{get, AdminRole, true},
		{get, UserRole, true},
		{get, NoAuthRole, false},
		{update, AdminRole, true},
		{update, UserRole, false},
		{update, NoAuthRole, false},
	} {
		if got := IsUserAuthorised(test.method, test.role); got != test.want {
			t.Errorf("IsUserAuthorised(%q, %s) = %v, want %v", test.method, test.role, got, test.want)
		}
	}

	// Neither is reachable without a token.
	for _, method := range []string{get, update} {
		if !RequiresAuth(method) {
			t.Errorf("%q should require auth", method)
		}
	}
}

func TestInviteAuthorisation(t *testing.T) {
	// Managing invites is an admin action, and needs a token.
	for _, method := range []string{
		"/woodhouse.api.v2.clients.UserService/CreateInvite",
		"/woodhouse.api.v2.clients.UserService/ListInvites",
		"/woodhouse.api.v2.clients.UserService/RevokeInvite",
	} {
		if !RequiresAuth(method) {
			t.Errorf("%q should require auth", method)
		}
		for role, want := range map[Role]bool{AdminRole: true, UserRole: false, NoAuthRole: false} {
			if got := IsUserAuthorised(method, role); got != want {
				t.Errorf("IsUserAuthorised(%q, %s) = %v, want %v", method, role, got, want)
			}
		}
	}

	// Accepting one is how a person with no account gets a session, so it
	// cannot ask for one. It is not a role-gated user method either.
	const accept = "/woodhouse.api.v2.clients.UserAuthService/AcceptInvite"
	if RequiresAuth(accept) {
		t.Errorf("%q should not require auth", accept)
	}
	if IsUserMethod(accept) {
		t.Errorf("%q should not be a user method", accept)
	}
}

func TestSystemServiceIsAdminOnlyUserMethod(t *testing.T) {
	const method = "/woodhouse.api.v2.clients.SystemService/FactoryReset"

	// Not a user method would mean any paired client (bridge) could call it.
	if !IsUserMethod(method) {
		t.Fatalf("%q must be a user method", method)
	}
	if !RequiresAuth(method) {
		t.Fatalf("%q must require auth", method)
	}
	for role, want := range map[Role]bool{AdminRole: true, UserRole: false, NoAuthRole: false} {
		if got := IsUserAuthorised(method, role); got != want {
			t.Errorf("IsUserAuthorised(%q, %s) = %v, want %v", method, role, got, want)
		}
	}
}

func TestEverySystemServiceMethodIsAdminOnly(t *testing.T) {
	// The update RPCs start installs and reboots, and set when they run.
	for _, rpc := range []string{
		"GetSystemInfo", "GetUpdateReports", "GetWifiStatus", "ScanWifi", "JoinWifi", "SetSSH", "Reboot",
		"FactoryReset", "SetRemoteSupport", "GetUpdateStatus", "CheckForUpdate", "InstallUpdate",
		"SetUpdatePolicy", "GetUpdateWindow", "SetUpdateWindow",
	} {
		method := "/woodhouse.api.v2.clients.SystemService/" + rpc
		if !IsUserMethod(method) || !RequiresAuth(method) {
			t.Fatalf("%q must be an authenticated user method", method)
		}
		for role, want := range map[Role]bool{AdminRole: true, UserRole: false, NoAuthRole: false} {
			if got := IsUserAuthorised(method, role); got != want {
				t.Errorf("IsUserAuthorised(%q, %s) = %v, want %v", method, role, got, want)
			}
		}
	}
}

func TestClientInstallServiceIsAdminOnlyUserMethod(t *testing.T) {
	// Not a user method would mean any paired client (bridge) could install
	// containers on the host with its own token.
	for _, rpc := range []string{
		"GetEngineStatus", "GetCatalogue", "Install", "ConfigureClient", "Uninstall",
		"StartClient", "StopClient", "RestartClient", "ListInstalled", "WatchInstalled", "StreamLogs",
		"GetFirewall", "Update", "Rollback", "SetAutoUpdate", "DismissUpdate",
	} {
		method := "/woodhouse.api.v2.clients.ClientInstallService/" + rpc
		if !IsUserMethod(method) {
			t.Fatalf("%q must be a user method", method)
		}
		if !RequiresAuth(method) {
			t.Fatalf("%q must require auth", method)
		}
		for role, want := range map[Role]bool{AdminRole: true, UserRole: false, NoAuthRole: false} {
			if got := IsUserAuthorised(method, role); got != want {
				t.Errorf("IsUserAuthorised(%q, %s) = %v, want %v", method, role, got, want)
			}
		}
	}
}

func TestHistoryServiceIsUserReadableUserMethod(t *testing.T) {
	// Not a user method would let any paired client (bridge) read every
	// device's history with its own token.
	for _, rpc := range []string{"ListSeries", "QuerySeries", "QueryEvents", "QueryActions"} {
		method := "/woodhouse.api.v2.clients.HistoryService/" + rpc
		if !IsUserMethod(method) {
			t.Fatalf("%q must be a user method", method)
		}
		if !RequiresAuth(method) {
			t.Fatalf("%q must require auth", method)
		}
		for role, want := range map[Role]bool{AdminRole: true, UserRole: true, NoAuthRole: false} {
			if got := IsUserAuthorised(method, role); got != want {
				t.Errorf("IsUserAuthorised(%q, %s) = %v, want %v", method, role, got, want)
			}
		}
	}

	// A method added to the service without a policy entry fails the coverage check.
	added := "/woodhouse.api.v2.clients.HistoryService/SomeNewMethod"
	err := VerifyPolicyCoverage(append(registeredMethods(t), added))
	if err == nil || !strings.Contains(err.Error(), added) {
		t.Errorf("expected the coverage check to name %q, got %v", added, err)
	}
}
