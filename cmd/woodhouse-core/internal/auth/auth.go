package auth

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// noAuthMethods are the RPCs callable without an access token: login/refresh,
// accepting an invite (the invite token is the authorization), and the pairing
// handshake a client must complete before it has one.
var noAuthMethods = []string{
	"/woodhouse.api.v2.clients.UserAuthService/Login",
	"/woodhouse.api.v2.clients.UserAuthService/Refresh",
	"/woodhouse.api.v2.clients.UserAuthService/Logout",
	"/woodhouse.api.v2.clients.UserAuthService/AcceptInvite",
	"/woodhouse.api.v2.clients.AuthService/Pair",
	"/woodhouse.api.v2.clients.AuthService/Refresh",
	"/woodhouse.api.v2.clients.AuthService/Ping",
}

func RequiresAuth(method string) bool {
	return !slices.Contains(noAuthMethods, method)
}

// userServicePrefixes are the services called with user (not client) access
// tokens. Anything else is treated as a client method, callable by any
// paired client, so user-facing services must be listed here.
var userServicePrefixes = []string{
	"/woodhouse.api.v2.clients.UserService/",
	"/woodhouse.api.v2.clients.SystemService/",
	"/woodhouse.api.v2.clients.HistoryService/",
	"/woodhouse.api.v2.clients.ClientInstallService/",
}

func IsUserMethod(method string) bool {
	for _, prefix := range userServicePrefixes {
		if strings.HasPrefix(method, prefix) {
			return true
		}
	}
	return false
}

// roleMap is a map of method names (keys) and the list of roles which are allowed to access them.
var roleMap = map[string][]Role{
	"/woodhouse.api.v2.clients.UserService/GetClients":               {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.UserService/ClientsStream":            {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.UserService/PairingRequestsStream":    {AdminRole},
	"/woodhouse.api.v2.clients.UserService/ApprovePairing":           {AdminRole},
	"/woodhouse.api.v2.clients.UserService/DenyPairing":              {AdminRole},
	"/woodhouse.api.v2.clients.UserService/UnpairClient":             {AdminRole},
	"/woodhouse.api.v2.clients.UserService/ForgetClient":             {AdminRole},
	"/woodhouse.api.v2.clients.UserService/GetDevices":               {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.UserService/DevicesStream":            {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.UserService/RemoveDevice":             {AdminRole},
	"/woodhouse.api.v2.clients.UserService/SetEndpointLabel":         {AdminRole},
	"/woodhouse.api.v2.clients.UserService/FavoritesStream":          {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.UserService/AddFavorite":              {AdminRole},
	"/woodhouse.api.v2.clients.UserService/RemoveFavorite":           {AdminRole},
	"/woodhouse.api.v2.clients.UserService/GroupsStream":             {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.UserService/AddGroup":                 {AdminRole},
	"/woodhouse.api.v2.clients.UserService/UpdateGroup":              {AdminRole},
	"/woodhouse.api.v2.clients.UserService/RemoveGroup":              {AdminRole},
	"/woodhouse.api.v2.clients.UserService/ZonesStream":              {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.UserService/AddZone":                  {AdminRole},
	"/woodhouse.api.v2.clients.UserService/UpdateZone":               {AdminRole},
	"/woodhouse.api.v2.clients.UserService/RemoveZone":               {AdminRole},
	"/woodhouse.api.v2.clients.UserService/NotificationsStream":      {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.UserService/MarkNotificationRead":     {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.UserService/MarkAllNotificationsRead": {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.UserService/DismissNotification":      {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.UserService/SendTestNotification":     {AdminRole},
	"/woodhouse.api.v2.clients.UserService/SendAction":               {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.UserService/SendImageRequest":         {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.UserService/UsersStream":              {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.UserService/AddUser":                  {AdminRole},
	"/woodhouse.api.v2.clients.UserService/UpdateUser":               {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.UserService/RemoveUser":               {AdminRole},
	"/woodhouse.api.v2.clients.UserService/CreateInvite":             {AdminRole},
	"/woodhouse.api.v2.clients.UserService/ListInvites":              {AdminRole},
	"/woodhouse.api.v2.clients.UserService/RevokeInvite":             {AdminRole},
	"/woodhouse.api.v2.clients.UserService/ImagesStream":             {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.UserService/GetSettings":              {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.UserService/UpdateSettings":           {AdminRole},

	// History (time series) is read-only and open to every user.
	"/woodhouse.api.v2.clients.HistoryService/ListSeries":   {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.HistoryService/QuerySeries":  {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.HistoryService/QueryEvents":  {AdminRole, UserRole},
	"/woodhouse.api.v2.clients.HistoryService/QueryActions": {AdminRole, UserRole},

	// System management (woodhouse-os): admins only.
	"/woodhouse.api.v2.clients.SystemService/GetSystemInfo":    {AdminRole},
	"/woodhouse.api.v2.clients.SystemService/GetUpdateReports": {AdminRole},
	"/woodhouse.api.v2.clients.SystemService/GetWifiStatus":    {AdminRole},
	"/woodhouse.api.v2.clients.SystemService/ScanWifi":         {AdminRole},
	"/woodhouse.api.v2.clients.SystemService/JoinWifi":         {AdminRole},
	"/woodhouse.api.v2.clients.SystemService/SetSSH":           {AdminRole},
	"/woodhouse.api.v2.clients.SystemService/Reboot":           {AdminRole},
	"/woodhouse.api.v2.clients.SystemService/FactoryReset":     {AdminRole},
	"/woodhouse.api.v2.clients.SystemService/SetRemoteSupport": {AdminRole},
	"/woodhouse.api.v2.clients.SystemService/GetUpdateStatus":  {AdminRole},
	"/woodhouse.api.v2.clients.SystemService/CheckForUpdate":   {AdminRole},
	"/woodhouse.api.v2.clients.SystemService/InstallUpdate":    {AdminRole},
	"/woodhouse.api.v2.clients.SystemService/SetUpdatePolicy":  {AdminRole},
	"/woodhouse.api.v2.clients.SystemService/GetUpdateWindow":  {AdminRole},
	"/woodhouse.api.v2.clients.SystemService/SetUpdateWindow":  {AdminRole},

	// Client installer: admins only. It runs containers on the host.
	"/woodhouse.api.v2.clients.ClientInstallService/GetEngineStatus": {AdminRole},
	"/woodhouse.api.v2.clients.ClientInstallService/GetCatalogue":    {AdminRole},
	"/woodhouse.api.v2.clients.ClientInstallService/Install":         {AdminRole},
	"/woodhouse.api.v2.clients.ClientInstallService/ConfigureClient": {AdminRole},
	"/woodhouse.api.v2.clients.ClientInstallService/Uninstall":       {AdminRole},
	"/woodhouse.api.v2.clients.ClientInstallService/StartClient":     {AdminRole},
	"/woodhouse.api.v2.clients.ClientInstallService/StopClient":      {AdminRole},
	"/woodhouse.api.v2.clients.ClientInstallService/RestartClient":   {AdminRole},
	"/woodhouse.api.v2.clients.ClientInstallService/ListInstalled":   {AdminRole},
	"/woodhouse.api.v2.clients.ClientInstallService/StreamLogs":      {AdminRole},
	"/woodhouse.api.v2.clients.ClientInstallService/WatchInstalled":  {AdminRole},
	"/woodhouse.api.v2.clients.ClientInstallService/GetFirewall":     {AdminRole},
	"/woodhouse.api.v2.clients.ClientInstallService/Update":          {AdminRole},
	"/woodhouse.api.v2.clients.ClientInstallService/Rollback":        {AdminRole},
	"/woodhouse.api.v2.clients.ClientInstallService/SetAutoUpdate":   {AdminRole},
	"/woodhouse.api.v2.clients.ClientInstallService/DismissUpdate":   {AdminRole},
}

func IsUserAuthorised(method string, role Role) bool {
	if roles, found := roleMap[method]; found {
		return slices.Contains(roles, role)
	}
	return false
}

// VerifyPolicyCoverage cross-checks this package's policy tables against the
// RPCs actually registered on the server, and reports every mismatch it finds.
// It catches drift in both directions:
//
//   - A policy entry naming a method that no longer exists. Harmless in itself
//     (gRPC rejects unknown methods before the interceptor runs) but it is dead
//     data that outlives the feature and reads like a live capability.
//   - A registered UserService method with no policy entry. IsUserAuthorised
//     fails closed, so this silently denies every user rather than failing
//     loudly at the point the RPC was added.
//
// methods are full gRPC method names, e.g.
// "/woodhouse.api.v2.clients.UserService/GetClients".
func VerifyPolicyCoverage(methods []string) error {
	registered := make(map[string]struct{}, len(methods))
	for _, method := range methods {
		registered[method] = struct{}{}
	}

	var problems []string
	for method := range roleMap {
		if _, found := registered[method]; !found {
			problems = append(problems, fmt.Sprintf("role policy names unregistered method %q", method))
		}
	}
	for _, method := range noAuthMethods {
		if _, found := registered[method]; !found {
			problems = append(problems, fmt.Sprintf("unauthenticated allowlist names unregistered method %q", method))
		}
	}
	for method := range registered {
		if !IsUserMethod(method) {
			continue
		}
		if _, found := roleMap[method]; !found {
			problems = append(problems, fmt.Sprintf("registered method %q has no role policy", method))
		}
	}

	if len(problems) == 0 {
		return nil
	}
	// Map iteration order is random; sort so the error is reproducible.
	slices.Sort(problems)
	return errors.New(strings.Join(problems, "; "))
}
