package users

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/jimjibone/log"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-core/apitools"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/clients"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/config"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/core"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/auth"
	"github.com/jimjibone/woodhouse-core/shared/random"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type UserService struct {
	clientsapi.UnimplementedUserServiceServer
	log                 *log.Context
	deviceManager       *core.DeviceManager
	favoritesManager    *core.FavoritesManager
	groupManager        *core.GroupManager
	zoneManager         *core.ZoneManager
	notificationManager *core.NotificationManager
	userManager         *core.UserManager
	inviteManager       *core.InviteManager
	clientManager       *core.ClientManager
	settingsManager     *core.SettingsManager
	clientJwt           *clients.JWTManager
	userJwt             *JWTManager
}

func NewUserService(deviceManager *core.DeviceManager, favoritesManager *core.FavoritesManager, groupManager *core.GroupManager, zoneManager *core.ZoneManager, notificationManager *core.NotificationManager, userManager *core.UserManager, inviteManager *core.InviteManager, clientManager *core.ClientManager, settingsManager *core.SettingsManager, clientJwt *clients.JWTManager, userJwt *JWTManager) *UserService {
	service := &UserService{
		log:                 log.NewContext(log.DefaultLogger, "user-service", log.DebugLevel),
		deviceManager:       deviceManager,
		favoritesManager:    favoritesManager,
		groupManager:        groupManager,
		zoneManager:         zoneManager,
		notificationManager: notificationManager,
		userManager:         userManager,
		inviteManager:       inviteManager,
		clientManager:       clientManager,
		settingsManager:     settingsManager,
		clientJwt:           clientJwt,
		userJwt:             userJwt,
	}
	return service
}

func (service *UserService) GetClients(req *clientsapi.GetClientsRequest, server clientsapi.UserService_GetClientsServer) error {
	claims := server.Context().Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if claims.Role != auth.AdminRole {
		return status.Errorf(codes.PermissionDenied, "not allowed to view clients")
	}
	if service.clientManager == nil {
		return status.Errorf(codes.FailedPrecondition, "client manager not configured")
	}

	clients := service.clientManager.GetClients()
	for _, client := range clients {
		err := server.Send(client.Pb())
		if err != nil {
			service.log.Errorf("failed to send clients: %s", err)
			return status.Errorf(codes.Internal, "failed to send clients")
		}
	}
	return nil
}

func (service *UserService) ClientsStream(req *clientsapi.ClientsStreamRequest, server clientsapi.UserService_ClientsStreamServer) error {
	claims := server.Context().Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if claims.Role != auth.AdminRole {
		return status.Errorf(codes.PermissionDenied, "not allowed to view clients")
	}
	if service.clientManager == nil {
		return status.Errorf(codes.FailedPrecondition, "client manager not configured")
	}

	service.log.Debugf("clients stream started")
	defer service.log.Debugf("clients stream finished")

	revocations := service.userJwt.SubscribeRevocations()
	defer revocations.Close()

	sub := service.clientManager.GetClientListener()
	defer sub.Close()

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-server.Context().Done():
			return status.Errorf(codes.Canceled, "context canceled")

		case revoked := <-revocations.Sub():
			if revoked == claims.RefreshUUID {
				return status.Error(codes.Unauthenticated, "session revoked")
			}

		case <-ticker.C:
			err := server.Send(&clientsapi.ClientsStreamResponse{})
			if err != nil {
				service.log.Errorf("failed to send clients stream keepalive: %s", err)
				return status.Errorf(codes.Internal, "failed to send keepalive")
			}

		case update := <-sub.Sub():
			if update.Updated != nil {
				err := server.Send(&clientsapi.ClientsStreamResponse{Client: update.Updated.Pb()})
				if err != nil {
					service.log.Errorf("failed to send clients stream update: %s", err)
					return status.Errorf(codes.Internal, "failed to send update")
				}
			}
			if update.Removed != nil {
				err := server.Send(&clientsapi.ClientsStreamResponse{ClientRemoved: *update.Removed})
				if err != nil {
					service.log.Errorf("failed to send clients stream removal: %s", err)
					return status.Errorf(codes.Internal, "failed to send removal")
				}
			}
		}
	}
}

func (service *UserService) PairingRequestsStream(req *clientsapi.PairingRequestsStreamRequest, server clientsapi.UserService_PairingRequestsStreamServer) error {
	claims := server.Context().Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if claims.Role != auth.AdminRole {
		return status.Errorf(codes.PermissionDenied, "not allowed to view pairing requests")
	}
	if service.clientManager == nil {
		return status.Errorf(codes.FailedPrecondition, "client manager not configured")
	}

	service.log.Debugf("pairing requests stream started")
	defer service.log.Debugf("pairing requests stream finished")

	revocations := service.userJwt.SubscribeRevocations()
	defer revocations.Close()

	sub := service.clientManager.GetPairingListener()
	defer sub.Close()

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-server.Context().Done():
			return status.Errorf(codes.Canceled, "context canceled")

		case revoked := <-revocations.Sub():
			if revoked == claims.RefreshUUID {
				return status.Error(codes.Unauthenticated, "session revoked")
			}

		case <-ticker.C:
			err := server.Send(&clientsapi.PairingRequestsStreamResponse{})
			if err != nil {
				service.log.Errorf("failed to send pairing requests stream keepalive: %s", err)
				return status.Errorf(codes.Internal, "failed to send keepalive")
			}

		case update := <-sub.Sub():
			msg := &clientsapi.PairingRequestsStreamResponse{}
			if update.Updated != nil {
				msg.PairingRequest = update.Updated.Pb()
			}
			if update.Removed != nil {
				msg.PairingRemoved = *update.Removed
			}
			err := server.Send(msg)
			if err != nil {
				service.log.Errorf("failed to send pairing requests stream update: %s", err)
				return status.Errorf(codes.Internal, "failed to send update")
			}
		}
	}
}

func (service *UserService) ApprovePairing(ctx context.Context, req *clientsapi.ApprovePairingRequest) (*clientsapi.ApprovePairingResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if claims.Role != auth.AdminRole {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to approve pairing")
	}
	if req.GetRequestId() == "" {
		return nil, status.Errorf(codes.InvalidArgument, "request_id not defined")
	}
	if service.clientManager == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "client manager not configured")
	}

	if err := service.clientManager.ConfirmPairingRequest(req.GetRequestId()); err != nil {
		if err == core.ErrPairingNotFound {
			return nil, status.Errorf(codes.NotFound, "pairing request not found")
		}
		return nil, status.Errorf(codes.Internal, "failed to approve pairing")
	}

	return &clientsapi.ApprovePairingResponse{}, nil
}

func (service *UserService) DenyPairing(ctx context.Context, req *clientsapi.DenyPairingRequest) (*clientsapi.DenyPairingResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if claims.Role != auth.AdminRole {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to deny pairing")
	}
	if req.GetRequestId() == "" {
		return nil, status.Errorf(codes.InvalidArgument, "request_id not defined")
	}
	if service.clientManager == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "client manager not configured")
	}

	if err := service.clientManager.RemovePairingRequest(req.GetRequestId()); err != nil {
		if err == core.ErrPairingNotFound {
			return nil, status.Errorf(codes.NotFound, "pairing request not found")
		}
		return nil, status.Errorf(codes.Internal, "failed to deny pairing")
	}

	return &clientsapi.DenyPairingResponse{}, nil
}

func (service *UserService) UnpairClient(ctx context.Context, req *clientsapi.UnpairClientRequest) (*clientsapi.UnpairClientResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if claims.Role != auth.AdminRole {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to unpair client")
	}
	if req.GetClientId() == "" {
		return nil, status.Errorf(codes.InvalidArgument, "client_id not defined")
	}
	if service.clientManager == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "client manager not configured")
	}

	if err := service.clientManager.SetClientPaired(req.GetClientId(), false); err != nil {
		if err == core.ErrClientNotFound {
			return nil, status.Errorf(codes.NotFound, "client not found")
		}
		return nil, status.Errorf(codes.Internal, "failed to unpair client")
	}

	if service.clientJwt == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "client jwt manager not configured")
	}
	service.clientJwt.RevokeClient(req.GetClientId())

	return &clientsapi.UnpairClientResponse{}, nil
}

func (service *UserService) ForgetClient(ctx context.Context, req *clientsapi.ForgetClientRequest) (*clientsapi.ForgetClientResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if claims.Role != auth.AdminRole {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to forget client")
	}
	if req.GetClientId() == "" {
		return nil, status.Errorf(codes.InvalidArgument, "client_id not defined")
	}
	if service.clientManager == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "client manager not configured")
	}
	if service.clientJwt == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "client jwt manager not configured")
	}

	if err := service.clientManager.ForgetClient(req.GetClientId()); err != nil {
		if err == core.ErrClientNotFound {
			return nil, status.Errorf(codes.NotFound, "client not found")
		}
		return nil, status.Errorf(codes.Internal, "failed to forget client")
	}

	service.clientJwt.RevokeClient(req.GetClientId())

	return &clientsapi.ForgetClientResponse{}, nil
}

func (service *UserService) GetDevices(req *clientsapi.GetDevicesRequest, server clientsapi.UserService_GetDevicesServer) error {
	devices := service.deviceManager.GetDevices()
	for dev := range devices {
		err := server.Send(service.deviceManager.ApplyUserLabels(dev))
		if err != nil {
			service.log.Errorf("failed to send devices: %s", err)
			return status.Errorf(codes.Internal, "failed to send devices")
		}
	}
	return nil
}

func (service *UserService) DevicesStream(req *clientsapi.DevicesStreamRequest, server clientsapi.UserService_DevicesStreamServer) error {
	claims := server.Context().Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return status.Errorf(codes.PermissionDenied, "no claims in request")
	}

	service.log.Debugf("devices stream started")
	defer service.log.Debugf("devices stream finished")

	revocations := service.userJwt.SubscribeRevocations()
	defer revocations.Close()

	sub := service.deviceManager.GetDeviceUpdates()
	defer sub.Close()

	isInFilter := func(deviceID string, filter []string) bool {
		if len(filter) == 0 {
			return true
		}
		for _, id := range filter {
			if deviceID == id {
				return true
			}
		}
		return false
	}

	// Replayed events are covered by the replay, so a live copy of one is
	// dropped. The live subscription above started first so none are missed
	// between the snapshots and the live updates. An empty filter means all
	// devices.
	var filterIDs []string
	if len(req.IncludeDeviceIds) > 0 {
		filterIDs = req.IncludeDeviceIds
	}
	replay := service.deviceManager.EventsSince(filterIDs, req.GetEventsSince())
	lastReplayed := uint64(0)
	if req.GetEventsSince() != nil {
		lastReplayed = replay.Last
	}

	// Report lost events on the first response, whatever it is.
	eventsLost := replay.Lost
	send := func(res *clientsapi.DevicesStreamResponse) error {
		res.EventsLost = eventsLost
		eventsLost = false
		return server.Send(res)
	}

	// Start by sending the full list of devices.
	for dev := range service.deviceManager.GetDevices() {
		if isInFilter(dev.GetId(), req.IncludeDeviceIds) {
			err := send(&clientsapi.DevicesStreamResponse{
				Device: service.deviceManager.ApplyUserLabels(dev),
			})
			if err != nil {
				service.log.Errorf("failed to send device stream: %s", err)
				return status.Errorf(codes.Internal, "failed to send device")
			}
		}
	}

	// Send an empty device to indicate the end of the initial list.
	err := send(&clientsapi.DevicesStreamResponse{})
	if err != nil {
		service.log.Errorf("failed to send empty device: %s", err)
		return status.Errorf(codes.Internal, "failed to send empty device")
	}

	// Then the events buffered since the requested cursor.
	for _, dev := range core.ReplayUpdates(replay.Events) {
		err := send(&clientsapi.DevicesStreamResponse{
			Device: dev,
		})
		if err != nil {
			service.log.Errorf("failed to send device stream replay: %s", err)
			return status.Errorf(codes.Internal, "failed to send device replay")
		}
	}

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	// Now send updates.
	for {
		select {
		case <-server.Context().Done():
			return status.Errorf(codes.Canceled, "context canceled")

		case revoked := <-revocations.Sub():
			if revoked == claims.RefreshUUID {
				return status.Error(codes.Unauthenticated, "session revoked")
			}

		case <-ticker.C:
			// Send an empty Device message as a keepalive for the client.
			err := send(&clientsapi.DevicesStreamResponse{})
			if err != nil {
				service.log.Errorf("failed to send device stream keepalive: %s", err)
				return status.Errorf(codes.Internal, "failed to send device keepalive")
			}

		case update := <-sub.Sub():
			if update.Update != nil {
				if isInFilter(update.Update.GetId(), req.IncludeDeviceIds) {
					live := core.TrimReplayedEvents(update.Update, lastReplayed)
					if live == nil {
						continue
					}
					err := send(&clientsapi.DevicesStreamResponse{
						Device: service.deviceManager.ApplyUserLabels(live),
					})
					if err != nil {
						service.log.Errorf("failed to send device stream update: %s", err)
						return status.Errorf(codes.Internal, "failed to send device update")
					}
				}
			} else if update.RemovedID != "" {
				if isInFilter(update.RemovedID, req.IncludeDeviceIds) {
					err := send(&clientsapi.DevicesStreamResponse{
						DeviceRemoved: update.RemovedID,
					})
					if err != nil {
						service.log.Errorf("failed to send device stream remove update: %s", err)
						return status.Errorf(codes.Internal, "failed to send device remove update")
					}
				}
			}
		}
	}
}

func (service *UserService) RemoveDevice(ctx context.Context, req *clientsapi.RemoveDeviceRequest) (*clientsapi.RemoveDeviceResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if claims.Role != auth.AdminRole {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to remove device")
	}
	if req.GetDeviceId() == "" {
		return nil, status.Errorf(codes.InvalidArgument, "device_id not defined")
	}
	if service.deviceManager == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "device manager not configured")
	}

	if err := service.deviceManager.RemoveDevice(req.GetDeviceId(), false); err != nil {
		if err == core.ErrDeviceIsGroup {
			// Try using the group removal which will handle the group device.
			_, err := service.RemoveGroup(ctx, &clientsapi.RemoveGroupRequest{
				Id: req.GetDeviceId(),
			})
			if err != nil {
				return nil, err
			}
			return &clientsapi.RemoveDeviceResponse{}, nil
		}

		if err == core.ErrDeviceNotFound {
			return nil, status.Errorf(codes.NotFound, "device not found")
		}
		if err == core.ErrDeviceIsOnline {
			return nil, status.Errorf(codes.FailedPrecondition, "device is online, cannot remove")
		}
		return nil, status.Errorf(codes.Internal, "failed to remove device: %s", err)
	}

	return &clientsapi.RemoveDeviceResponse{}, nil
}

func (service *UserService) SetEndpointLabel(ctx context.Context, req *clientsapi.SetEndpointLabelRequest) (*clientsapi.SetEndpointLabelResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if claims.Role != auth.AdminRole {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to set endpoint labels")
	}
	if req.GetDeviceId() == "" {
		return nil, status.Errorf(codes.InvalidArgument, "device_id not defined")
	}
	if req.GetEndpointId() == "" {
		return nil, status.Errorf(codes.InvalidArgument, "endpoint_id not defined")
	}
	if service.deviceManager == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "device manager not configured")
	}

	// An empty label clears the user's label.
	err := service.deviceManager.SetEndpointLabel(req.GetDeviceId(), req.GetEndpointId(), strings.TrimSpace(req.GetLabel()))
	switch err {
	case nil:
		return &clientsapi.SetEndpointLabelResponse{}, nil
	case core.ErrDeviceNotFound:
		return nil, status.Errorf(codes.NotFound, "device not found")
	case core.ErrEndpointNotFound:
		return nil, status.Errorf(codes.NotFound, "endpoint not found")
	}
	return nil, status.Errorf(codes.Internal, "failed to set endpoint label: %s", err)
}

func (service *UserService) FavoritesStream(req *clientsapi.FavoritesStreamRequest, server clientsapi.UserService_FavoritesStreamServer) error {
	claims := server.Context().Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return status.Errorf(codes.PermissionDenied, "no claims in request")
	}

	service.log.Debugf("favorites stream started")
	defer service.log.Debugf("favorites stream finished")

	revocations := service.userJwt.SubscribeRevocations()
	defer revocations.Close()

	lis := service.favoritesManager.GetListener()
	defer lis.Close()

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-server.Context().Done():
			return status.Errorf(codes.Canceled, "context canceled")

		case revoked := <-revocations.Sub():
			if revoked == claims.RefreshUUID {
				return status.Error(codes.Unauthenticated, "session revoked")
			}

		case <-ticker.C:
			// Send an empty Device message as a keepalive for the client.
			err := server.Send(&clientsapi.FavoritesStreamResponse{})
			if err != nil {
				service.log.Errorf("failed to send favorite stream keepalive: %s", err)
				return status.Errorf(codes.Internal, "failed to send keepalive")
			}

		case update := <-lis.Sub():
			msg := &clientsapi.FavoritesStreamResponse{}
			if update.Updated != nil {
				msg.DeviceService = update.Updated.Pb()
			}
			if update.Removed != nil {
				msg.KeyRemoved = update.Removed.Key()
			}
			err := server.Send(msg)
			if err != nil {
				service.log.Errorf("failed to send favorite stream update: %s", err)
				return status.Errorf(codes.Internal, "failed to send update")
			}
		}
	}
}

func (service *UserService) AddFavorite(ctx context.Context, req *clientsapi.AddFavoriteRequest) (*clientsapi.AddFavoriteResponse, error) {
	if req.GetDeviceId() == "" {
		return nil, status.Errorf(codes.InvalidArgument, "device_id not defined")
	}
	if req.GetEndpointId() == "" {
		return nil, status.Errorf(codes.InvalidArgument, "endpoint_id not defined")
	}
	if req.GetServiceId() == "" {
		return nil, status.Errorf(codes.InvalidArgument, "service_id not defined")
	}
	service.deviceManager.SetFavorite(req.DeviceId, req.EndpointId, req.ServiceId, true)
	return &clientsapi.AddFavoriteResponse{}, nil
}

func (service *UserService) RemoveFavorite(ctx context.Context, req *clientsapi.RemoveFavoriteRequest) (*clientsapi.RemoveFavoriteResponse, error) {
	if req.GetDeviceId() == "" {
		return nil, status.Errorf(codes.InvalidArgument, "device_id not defined")
	}
	if req.GetEndpointId() == "" {
		return nil, status.Errorf(codes.InvalidArgument, "endpoint_id not defined")
	}
	if req.GetServiceId() == "" {
		return nil, status.Errorf(codes.InvalidArgument, "service_id not defined")
	}
	service.deviceManager.SetFavorite(req.DeviceId, req.EndpointId, req.ServiceId, false)
	return &clientsapi.RemoveFavoriteResponse{}, nil
}

func (service *UserService) GroupsStream(req *clientsapi.GroupsStreamRequest, server clientsapi.UserService_GroupsStreamServer) error {
	claims := server.Context().Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return status.Errorf(codes.PermissionDenied, "no claims in request")
	}

	service.log.Debugf("group stream started")
	defer service.log.Debugf("group stream finished")

	revocations := service.userJwt.SubscribeRevocations()
	defer revocations.Close()

	lis := service.groupManager.GetListener()
	defer lis.Close()

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-server.Context().Done():
			return status.Errorf(codes.Canceled, "context canceled")

		case revoked := <-revocations.Sub():
			if revoked == claims.RefreshUUID {
				return status.Error(codes.Unauthenticated, "session revoked")
			}

		case <-ticker.C:
			// Send an empty message as a keepalive for the client.
			err := server.Send(&clientsapi.GroupsStreamResponse{})
			if err != nil {
				service.log.Errorf("failed to send group stream keepalive: %s", err)
				return status.Errorf(codes.Internal, "failed to send keepalive")
			}

		case update := <-lis.Sub():
			msg := &clientsapi.GroupsStreamResponse{}
			if update.Updated != nil {
				msg.GroupUpdate = update.Updated.Pb()
			}
			if update.Removed != nil {
				msg.RemovedId = *update.Removed
			}
			err := server.Send(msg)
			if err != nil {
				service.log.Errorf("failed to send group stream update: %s", err)
				return status.Errorf(codes.Internal, "failed to send update")
			}
		}
	}
}

func (service *UserService) AddGroup(ctx context.Context, req *clientsapi.AddGroupRequest) (*clientsapi.AddGroupResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if claims.Role != auth.AdminRole {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to add groups")
	}
	if req.GetName() == "" {
		return nil, status.Errorf(codes.InvalidArgument, "name not defined")
	}
	if req.GetType() == clientsapi.Service_UNDEFINED {
		return nil, status.Errorf(codes.InvalidArgument, "type not defined")
	}

	// Determine the service ID based on the type.
	serviceID := apitools.DefaultServiceID(req.GetType())
	if serviceID == "" {
		return nil, status.Errorf(codes.InvalidArgument, "type not supported")
	}

	// Generate a unique ID for the group.
	groupID, err := random.GenerateRandomString(10)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate group id: %s", err)
	}

	// Create the group and add it to the manager.
	members := make([]*core.GroupMember, len(req.GetMembers()))
	for i, member := range req.GetMembers() {
		members[i] = &core.GroupMember{
			DeviceID:   member.GetDeviceId(),
			EndpointID: member.GetEndpointId(),
			ServiceID:  member.GetServiceId(),
		}
	}
	group := core.NewGroup(groupID, serviceID, req.GetName(), req.GetType(), members)
	err = service.groupManager.AddGroup(group)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to add group: %s", err)
	}

	return &clientsapi.AddGroupResponse{
		Group: group.Pb(),
	}, nil
}

func (service *UserService) UpdateGroup(ctx context.Context, req *clientsapi.UpdateGroupRequest) (*clientsapi.UpdateGroupResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if claims.Role != auth.AdminRole {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to update groups")
	}
	if req.GetId() == "" {
		return nil, status.Errorf(codes.InvalidArgument, "id not defined")
	}
	if req.Name != nil {
		err := service.groupManager.UpdateGroupName(req.GetId(), req.GetName())
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to update group name: %s", err)
		}
	}
	if len(req.GetMembers()) > 0 {
		members := make([]*core.GroupMember, len(req.GetMembers()))
		for i, member := range req.GetMembers() {
			members[i] = &core.GroupMember{
				DeviceID:   member.GetDeviceId(),
				EndpointID: member.GetEndpointId(),
				ServiceID:  member.GetServiceId(),
			}
		}
		err := service.groupManager.UpdateGroupMembers(req.GetId(), members)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to update group members: %s", err)
		}
	}
	return &clientsapi.UpdateGroupResponse{}, nil
}

func (service *UserService) RemoveGroup(ctx context.Context, req *clientsapi.RemoveGroupRequest) (*clientsapi.RemoveGroupResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if claims.Role != auth.AdminRole {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to remove groups")
	}
	if req.GetId() == "" {
		return nil, status.Errorf(codes.InvalidArgument, "id not defined")
	}

	err := service.groupManager.RemoveGroup(req.GetId())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to remove group: %s", err)
	}

	return &clientsapi.RemoveGroupResponse{}, nil
}

// zoneIconPattern is a deliberately loose sanity check. The icon is an opaque
// key the client maps onto its own icon set - the server has no business
// knowing which names are valid, only that the value is a short, boring
// identifier rather than arbitrary text.
var zoneIconPattern = regexp.MustCompile(`^[a-z0-9-]+$`)

func validZoneIcon(icon string) error {
	if icon == "" {
		return errors.New("icon not defined")
	}
	if len(icon) > 64 {
		return errors.New("icon too long")
	}
	if !zoneIconPattern.MatchString(icon) {
		return errors.New("icon must be lowercase letters, digits and hyphens")
	}
	return nil
}

func (service *UserService) ZonesStream(req *clientsapi.ZonesStreamRequest, server clientsapi.UserService_ZonesStreamServer) error {
	claims := server.Context().Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return status.Errorf(codes.PermissionDenied, "no claims in request")
	}

	service.log.Debugf("zone stream started")
	defer service.log.Debugf("zone stream finished")

	revocations := service.userJwt.SubscribeRevocations()
	defer revocations.Close()

	lis := service.zoneManager.GetListener()
	defer lis.Close()

	heartbeat := func() *clientsapi.ZonesStreamResponse {
		return &clientsapi.ZonesStreamResponse{
			Update: &clientsapi.ZonesStreamResponse_Heartbeat{Heartbeat: &clientsapi.Heartbeat{}},
		}
	}

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-server.Context().Done():
			return status.Errorf(codes.Canceled, "context canceled")

		case revoked := <-revocations.Sub():
			if revoked == claims.RefreshUUID {
				return status.Error(codes.Unauthenticated, "session revoked")
			}

		case <-ticker.C:
			// Keepalive so the client can spot a dead stream.
			err := server.Send(heartbeat())
			if err != nil {
				service.log.Errorf("failed to send zone stream keepalive: %s", err)
				return status.Errorf(codes.Internal, "failed to send keepalive")
			}

		case update := <-lis.Sub():
			// The three manager states map one-to-one onto the three oneof
			// cases, so every response carries exactly one thing. An update
			// with neither field set is the manager's end-of-initial-batch
			// sentinel, which the client reads off the first heartbeat.
			msg := &clientsapi.ZonesStreamResponse{}
			switch {
			case update.Updated != nil:
				msg.Update = &clientsapi.ZonesStreamResponse_ZoneUpdate{ZoneUpdate: update.Updated.Pb()}
			case update.Removed != nil:
				msg.Update = &clientsapi.ZonesStreamResponse_RemovedId{RemovedId: *update.Removed}
			default:
				msg = heartbeat()
			}

			err := server.Send(msg)
			if err != nil {
				service.log.Errorf("failed to send zone stream update: %s", err)
				return status.Errorf(codes.Internal, "failed to send update")
			}
		}
	}
}

func (service *UserService) AddZone(ctx context.Context, req *clientsapi.AddZoneRequest) (*clientsapi.AddZoneResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if claims.Role != auth.AdminRole {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to add zones")
	}

	name := strings.TrimSpace(req.GetName())
	if name == "" {
		return nil, status.Errorf(codes.InvalidArgument, "name not defined")
	}
	if err := validZoneIcon(req.GetIcon()); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%s", err)
	}

	// Generate a unique ID for the zone.
	zoneID, err := random.GenerateRandomString(10)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to generate zone id: %s", err)
	}

	zone := core.NewZone(zoneID, name, req.GetIcon(), req.GetDeviceIds(), core.EndpointRefsFromPb(req.GetEndpoints())...)
	err = service.zoneManager.AddZone(zone)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to add zone: %s", err)
	}

	return &clientsapi.AddZoneResponse{
		Zone: zone.Pb(),
	}, nil
}

func (service *UserService) UpdateZone(ctx context.Context, req *clientsapi.UpdateZoneRequest) (*clientsapi.UpdateZoneResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if claims.Role != auth.AdminRole {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to update zones")
	}
	if req.GetId() == "" {
		return nil, status.Errorf(codes.InvalidArgument, "id not defined")
	}

	if req.Name != nil {
		name := strings.TrimSpace(req.GetName())
		if name == "" {
			return nil, status.Errorf(codes.InvalidArgument, "name cannot be empty")
		}
		if err := service.zoneManager.UpdateZoneName(req.GetId(), name); err != nil {
			return nil, zoneError("failed to update zone name", err)
		}
	}

	if req.Icon != nil {
		if err := validZoneIcon(req.GetIcon()); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%s", err)
		}
		if err := service.zoneManager.UpdateZoneIcon(req.GetId(), req.GetIcon()); err != nil {
			return nil, zoneError("failed to update zone icon", err)
		}
	}

	// Membership is only touched when the caller says so, so that clearing a
	// zone is expressible - an empty device list is a real edit, not a
	// "leave it alone".
	if req.GetSetDevices() {
		if err := service.zoneManager.SetZoneDevices(req.GetId(), req.GetDeviceIds()); err != nil {
			return nil, zoneError("failed to update zone devices", err)
		}
	}

	// Endpoint overrides likewise, so they can be cleared.
	if req.GetSetEndpoints() {
		if err := service.zoneManager.SetZoneEndpoints(req.GetId(), core.EndpointRefsFromPb(req.GetEndpoints())); err != nil {
			return nil, zoneError("failed to update zone endpoints", err)
		}
	}

	return &clientsapi.UpdateZoneResponse{}, nil
}

func (service *UserService) RemoveZone(ctx context.Context, req *clientsapi.RemoveZoneRequest) (*clientsapi.RemoveZoneResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if claims.Role != auth.AdminRole {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to remove zones")
	}
	if req.GetId() == "" {
		return nil, status.Errorf(codes.InvalidArgument, "id not defined")
	}

	err := service.zoneManager.RemoveZone(req.GetId())
	if err != nil {
		return nil, zoneError("failed to remove zone", err)
	}

	return &clientsapi.RemoveZoneResponse{}, nil
}

// zoneError maps a ZoneManager error onto a gRPC status. A missing zone is the
// caller naming something that is not there, not a server fault - the webui
// shows these messages verbatim, so the code decides whether the user sees a
// retryable failure or a correctable one.
func zoneError(what string, err error) error {
	if errors.Is(err, core.ErrZoneNotFound) {
		return status.Errorf(codes.NotFound, "%s: %s", what, err)
	}
	return status.Errorf(codes.InvalidArgument, "%s: %s", what, err)
}

// actionOrigin names the user that sent an action, for the history record.
func actionOrigin(ctx context.Context) string {
	claims, _ := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return "user:"
	}
	return "user:" + claims.Username
}

func (service *UserService) SendAction(req *clientsapi.ActionRequest, server clientsapi.UserService_SendActionServer) error {
	if req.DeviceId == "" {
		return status.Error(codes.InvalidArgument, "device_id required")
	}
	if req.EndpointId == "" {
		return status.Error(codes.InvalidArgument, "endpoint_id required")
	}
	if req.ServiceId == "" {
		return status.Error(codes.InvalidArgument, "service_id required")
	}

	actionID, clientID, err := service.deviceManager.PrepAction(req.GetDeviceId())
	if err != nil {
		return err
	}

	service.log.Infof("action %q for %q started: %s", actionID, clientID, req)
	defer service.log.Infof("action %q finished", actionID)

	req.ActionId = actionID
	origin := actionOrigin(server.Context())

	// A wrong action is reported to the requester as a final response.
	if err := service.deviceManager.ValidateAction(req); err != nil {
		var actionErr *core.ActionError
		if errors.As(err, &actionErr) {
			service.log.Infof("action %q rejected: %s", actionID, actionErr)
			res := actionErr.Response(actionID)
			service.deviceManager.PushRejectedAction(clientID, req, origin, res)
			return server.Send(res)
		}
		return err
	}

	sub := service.deviceManager.GetActionResponses()
	defer sub.Close()

	service.deviceManager.PushActionRequest(clientID, req, origin)

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	lastStatus := clientsapi.ActionResponse_UNDEFINED

	for {
		select {
		case <-ticker.C:
			// Time out requests if no status has been received.
			if lastStatus == clientsapi.ActionResponse_UNDEFINED {
				// Push the update out to the user. The final status is decided
				// here, so it is published for the history too.
				res := &clientsapi.ActionResponse{
					ActionId: actionID,
					Status:   clientsapi.ActionResponse_CANCELED,
					Details:  "client didn't respond",
				}
				service.deviceManager.PushActionResponse(clientID, res, false)
				err := server.Send(res)
				if err != nil {
					service.log.Warnf("action %q send err: %s", actionID, err)
					return status.Errorf(codes.Unknown, "failed to send")
				}
				return nil
			}

		case update := <-sub.Sub():
			if update.ClientID == clientID {
				service.log.Infof("action %q update: %s", actionID, update)
				if update.Response != nil {
					if update.Response.GetActionId() == actionID {
						// Update the last status.
						lastStatus = update.Response.Status

						// Push the update out to the user.
						err := server.Send(&clientsapi.ActionResponse{
							ActionId: actionID,
							Status:   update.Response.Status,
							Details:  update.Response.Details,
							Result:   update.Response.Result,
						})
						if err != nil {
							service.log.Warnf("action %q send err: %s", actionID, err)
							return status.Errorf(codes.Unknown, "failed to send")
						}

						// If status is final then return.
						if update.Response.Status >= clientsapi.ActionResponse_COMPLETE {
							return nil
						}
					}
				} else if update.Offline {
					// Push the update out to the user, and publish it for the
					// history.
					res := &clientsapi.ActionResponse{
						ActionId: actionID,
						Status:   clientsapi.ActionResponse_CANCELED,
						Details:  "client went offline",
					}
					service.deviceManager.PushActionResponse(clientID, res, false)
					err := server.Send(res)
					if err != nil {
						service.log.Warnf("action %q send err: %s", actionID, err)
						return status.Errorf(codes.Unknown, "failed to send")
					}
					return nil
				}
			}
		}
	}
}

func (service *UserService) SendImageRequest(req *clientsapi.UserImageRequest, server clientsapi.UserService_SendImageRequestServer) error {
	if req.DeviceId == "" {
		return status.Error(codes.InvalidArgument, "device_id required")
	}
	if req.EndpointId == "" {
		return status.Error(codes.InvalidArgument, "endpoint_id required")
	}
	if req.ServiceId == "" {
		return status.Error(codes.InvalidArgument, "service_id required")
	}
	if req.AttributeId == "" {
		return status.Error(codes.InvalidArgument, "attribute_id required")
	}

	// We can use this for image requests too.
	requestID, clientID, err := service.deviceManager.PrepAction(req.GetDeviceId())
	if err != nil {
		return err
	}

	service.log.Infof("image request %q for %q started", requestID, clientID)
	defer service.log.Infof("image request %q finished", requestID)

	// Build a plain ImageRequest for the bridge (no size hint - core resizes).
	bridgeReq := &clientsapi.ImageRequest{
		RequestId:   requestID,
		DeviceId:    req.DeviceId,
		EndpointId:  req.EndpointId,
		ServiceId:   req.ServiceId,
		AttributeId: req.AttributeId,
	}

	sub := service.deviceManager.GetImageResponses()
	defer sub.Close()

	service.deviceManager.PushImageRequest(clientID, bridgeReq)

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	lastStatus := clientsapi.ImageResponse_UNDEFINED

	for {
		select {
		case <-ticker.C:
			// Time out requests if no status has been received.
			if lastStatus == clientsapi.ImageResponse_UNDEFINED {
				// Push the update out to the user.
				err := server.Send(&clientsapi.ImageResponse{
					RequestId: requestID,
					Status:    clientsapi.ImageResponse_CANCELED,
					Details:   "client didn't respond",
				})
				if err != nil {
					service.log.Warnf("image response %q send err: %s", requestID, err)
					return status.Errorf(codes.Unknown, "failed to send")
				}
				return nil
			}

		case update := <-sub.Sub():
			if update.ClientID == clientID {
				service.log.Infof("image request %q update: %s", requestID, apitools.ImageResponseString(update.Response))
				if update.Response != nil {
					if update.Response.GetRequestId() == requestID {
						// Update the last status.
						lastStatus = update.Response.Status

						// On a successful completion, update the shared image cache
						// with full-res data; resize only for this caller's response.
						var sendData []byte
						if update.Response.Status == clientsapi.ImageResponse_COMPLETE && len(update.Response.Data) > 0 {
							service.deviceManager.UpdateImageCache(req.DeviceId, req.EndpointId, req.ServiceId, req.AttributeId, update.Response.Data, "image/jpeg")
							sendData, err = resizeJPEG(update.Response.Data, req.Width, req.Height)
							if err != nil {
								service.log.Warnf("image request %q resize err: %s", requestID, err)
								sendData = update.Response.Data
							}
						} else {
							sendData = update.Response.Data
						}

						// Push the update out to the user.
						err := server.Send(&clientsapi.ImageResponse{
							RequestId: requestID,
							Status:    update.Response.Status,
							Details:   update.Response.Details,
							Data:      sendData,
						})
						if err != nil {
							service.log.Warnf("image response %q send err: %s", requestID, err)
							return status.Errorf(codes.Unknown, "failed to send")
						}

						// If status is final then return.
						if update.Response.Status >= clientsapi.ImageResponse_COMPLETE {
							return nil
						}
					}
				} else if update.Offline {
					// Push the update out to the user.
					err := server.Send(&clientsapi.ImageResponse{
						RequestId: requestID,
						Status:    clientsapi.ImageResponse_CANCELED,
						Details:   "client went offline",
					})
					if err != nil {
						service.log.Warnf("image response %q send err: %s", requestID, err)
						return status.Errorf(codes.Unknown, "failed to send")
					}
					return nil
				}
			}
		}
	}
}

func (service *UserService) UsersStream(req *clientsapi.UsersStreamRequest, server clientsapi.UserService_UsersStreamServer) error {
	claims := server.Context().Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return status.Errorf(codes.PermissionDenied, "no claims in request")
	}

	service.log.Debugf("users stream started")
	defer service.log.Debugf("users stream finished")

	lis := service.userManager.GetListener()
	defer lis.Close()

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-server.Context().Done():
			return status.Errorf(codes.Canceled, "context canceled")

		case <-ticker.C:
			// Send an empty message as a keepalive for the client.
			err := server.Send(&clientsapi.UsersStreamResponse{})
			if err != nil {
				service.log.Errorf("failed to send users stream keepalive: %s", err)
				return status.Errorf(codes.Internal, "failed to send keepalive")
			}

		case update := <-lis.Sub():
			// Admins get everyone, users only get themselves.
			sendIt := false
			if claims.Role == auth.AdminRole {
				sendIt = true
			} else if update.Updated != nil && update.Updated.Username == claims.Username {
				sendIt = true
			}

			if sendIt {
				msg := &clientsapi.UsersStreamResponse{}
				if update.Updated != nil {
					msg.User = update.Updated.Pb()
				}
				if update.Removed != nil {
					msg.UserRemoved = *update.Removed
				}
				err := server.Send(msg)
				if err != nil {
					service.log.Errorf("failed to send users stream update: %s", err)
					return status.Errorf(codes.Internal, "failed to send update")
				}
			}
		}
	}
}

func (service *UserService) AddUser(ctx context.Context, req *clientsapi.AddUserRequest) (*clientsapi.AddUserResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}

	// Only admins can add users.
	if claims.Role != auth.AdminRole && claims.Username != req.Username {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to add users")
	}

	// Check that the request is valid.
	if req.Username == "" {
		return nil, status.Errorf(codes.InvalidArgument, "username not defined")
	}
	if req.Role != clientsapi.UserRole_USER_ROLE_ADMIN && req.Role != clientsapi.UserRole_USER_ROLE_USER {
		return nil, status.Errorf(codes.InvalidArgument, "role not defined")
	}
	if req.InitialPassword == "" {
		return nil, status.Errorf(codes.InvalidArgument, "initial password not defined")
	}

	user, err := core.NewUser(req.Username, req.Fullname, req.InitialPassword, auth.RoleFromPb(req.Role))
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to create user: %v", err)
	}

	// Force new users to reset their password on first login.
	user.ResetPassword = true

	// Add the user to the store.
	err = service.userManager.Store(user)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to add user: %v", err)
	}

	return &clientsapi.AddUserResponse{}, nil
}

func (service *UserService) UpdateUser(ctx context.Context, req *clientsapi.UpdateUserRequest) (*clientsapi.UpdateUserResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}

	// Only admins can change other users.
	if claims.Role != auth.AdminRole && claims.Username != req.Username {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to modify other user")
	}

	if req.Username == "" {
		return nil, status.Errorf(codes.InvalidArgument, "username not defined")
	}

	if req.Fullname != nil {
		err := service.userManager.SetFullname(req.Username, req.GetFullname())
		if err != nil {
			return nil, status.Errorf(codes.PermissionDenied, "%s", err)
		}
	}
	if req.Role != nil {
		// Only admins are allowed to do this.
		if claims.Role != auth.AdminRole {
			return nil, status.Errorf(codes.PermissionDenied, "only admins can change user roles")
		}

		// Admins are not allowed to change their own role.
		if claims.Username == req.Username {
			return nil, status.Errorf(codes.PermissionDenied, "not allowed to change own role")
		}

		err := service.userManager.SetRole(req.Username, auth.RoleFromPb(req.GetRole()))
		if err != nil {
			return nil, status.Errorf(codes.PermissionDenied, "%s", err)
		}
	}
	if req.Password != nil {
		if claims.Username == req.Username {
			// Changing your own password. The re-entered current password is
			// mandatory here even though the request is already authenticated:
			// without it, anyone holding a stolen session could change the
			// password and lock the real owner out of their own instance.
			if req.CurrentPassword == nil {
				return nil, status.Errorf(codes.InvalidArgument, "current password required to change your own password")
			}

			err := service.userManager.ChangePassword(req.Username, req.GetCurrentPassword(), req.GetPassword())
			switch {
			case errors.Is(err, core.ErrIncorrectPassword):
				// Deliberately not Unauthenticated: the webui treats that as a
				// dead session and signs the user out, which is the wrong
				// answer to a simple typo in the current-password field.
				return nil, status.Errorf(codes.PermissionDenied, "current password is incorrect")
			case errors.Is(err, core.ErrUserNotFound):
				return nil, status.Errorf(codes.NotFound, "%s", err)
			case err != nil:
				return nil, status.Errorf(codes.InvalidArgument, "%s", err)
			}

			// Evict every other session. A password change is how you recover
			// from a session you no longer trust, so leaving the other ones
			// alive until their refresh tokens expire would defeat the point.
			// This session is spared so the user isn't signed out of the tab
			// they just used.
			service.userJwt.RevokeUserRefreshTokens(req.Username, claims.RefreshUUID)
		} else {
			// Admin resetting somebody else's password (non-admins were
			// rejected above). No current-password check is possible here -
			// the admin doesn't know it - so the target is flagged instead
			// and must choose their own password before they can use the
			// app. This grants an attacker holding an admin session nothing
			// they couldn't already do by adding or deleting users.
			err := service.userManager.ResetPassword(req.Username, req.GetPassword())
			switch {
			case errors.Is(err, core.ErrUserNotFound):
				return nil, status.Errorf(codes.NotFound, "%s", err)
			case err != nil:
				return nil, status.Errorf(codes.InvalidArgument, "%s", err)
			}

			// All of the target's sessions go, including any the attacker we
			// are resetting against may be holding. They have no valid
			// password any more, so nothing is left for them to keep using.
			service.userJwt.RevokeUserRefreshTokens(req.Username, "")
		}
	}
	return &clientsapi.UpdateUserResponse{}, nil
}

func (service *UserService) RemoveUser(ctx context.Context, req *clientsapi.RemoveUserRequest) (*clientsapi.RemoveUserResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}

	// Only admins can remove other users.
	if claims.Role != auth.AdminRole && claims.Username != req.Username {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to remove other user")
	}

	if req.Username == "" {
		return nil, status.Errorf(codes.InvalidArgument, "username not defined")
	}

	// Admins are not allowed to remove themselves.
	if claims.Username == req.Username {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to remove self")
	}

	err := service.userManager.Delete(req.Username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "%s", err)
	}

	return &clientsapi.RemoveUserResponse{}, nil
}

func (service *UserService) CreateInvite(ctx context.Context, req *clientsapi.CreateInviteRequest) (*clientsapi.CreateInviteResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if claims.Role != auth.AdminRole {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to create invites")
	}

	if req.Role != clientsapi.UserRole_USER_ROLE_ADMIN && req.Role != clientsapi.UserRole_USER_ROLE_USER {
		return nil, status.Errorf(codes.InvalidArgument, "role not defined")
	}

	invite, token, err := service.inviteManager.Create(req.Username, req.Fullname, auth.RoleFromPb(req.Role), claims.Username)
	switch {
	case errors.Is(err, core.ErrUsernameTooShort):
		return nil, status.Errorf(codes.InvalidArgument, "%s", err)
	case errors.Is(err, core.ErrAlreadyExists):
		return nil, status.Errorf(codes.AlreadyExists, "username already in use")
	case err != nil:
		return nil, status.Errorf(codes.Internal, "failed to create invite: %s", err)
	}

	return &clientsapi.CreateInviteResponse{
		Invite: invite.Pb(),
		Token:  token,
	}, nil
}

func (service *UserService) ListInvites(ctx context.Context, req *clientsapi.ListInvitesRequest) (*clientsapi.ListInvitesResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if claims.Role != auth.AdminRole {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to view invites")
	}

	invites := service.inviteManager.List()
	res := &clientsapi.ListInvitesResponse{Invites: make([]*clientsapi.Invite, 0, len(invites))}
	for _, invite := range invites {
		res.Invites = append(res.Invites, invite.Pb())
	}
	return res, nil
}

func (service *UserService) RevokeInvite(ctx context.Context, req *clientsapi.RevokeInviteRequest) (*clientsapi.RevokeInviteResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if claims.Role != auth.AdminRole {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to revoke invites")
	}

	// An unknown id succeeds: the invite is gone either way.
	if err := service.inviteManager.Revoke(req.Id); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to revoke invite: %s", err)
	}

	return &clientsapi.RevokeInviteResponse{}, nil
}

func (service *UserService) ImagesStream(req *clientsapi.ImagesStreamRequest, server clientsapi.UserService_ImagesStreamServer) error {
	service.log.Debugf("images stream started")
	defer service.log.Debugf("images stream finished")

	sub := service.deviceManager.GetImageCacheUpdates()
	defer sub.Close()

	// Build a hint lookup keyed by "deviceID:endpointID:serviceID:attributeID".
	type sizeHint struct{ w, h uint32 }
	hints := make(map[string]sizeHint, len(req.SizeHints))
	for _, h := range req.SizeHints {
		key := h.DeviceId + ":" + h.EndpointId + ":" + h.ServiceId + ":" + h.AttributeId
		hints[key] = sizeHint{h.Width, h.Height}
	}

	resizeForHint := func(img *core.CachedImage) ([]byte, error) {
		key := img.DeviceID + ":" + img.EndpointID + ":" + img.ServiceID + ":" + img.AttributeID
		if hint, ok := hints[key]; ok {
			return resizeJPEG(img.Data, hint.w, hint.h)
		}
		return img.Data, nil
	}

	isInFilter := func(deviceID string, filter []string) bool {
		if len(filter) == 0 {
			return true
		}
		for _, id := range filter {
			if deviceID == id {
				return true
			}
		}
		return false
	}

	// Send the full cache snapshot first so the UI has something to show immediately.
	for img := range service.deviceManager.GetCachedImages() {
		if !isInFilter(img.DeviceID, req.DeviceIds) {
			continue
		}
		data, err := resizeForHint(img)
		if err != nil {
			service.log.Warnf("images stream: resize failed for %q: %s", img.DeviceID, err)
			data = img.Data
		}
		err = server.Send(&clientsapi.ImagesStreamResponse{
			DeviceId:    img.DeviceID,
			EndpointId:  img.EndpointID,
			ServiceId:   img.ServiceID,
			AttributeId: img.AttributeID,
			Data:        data,
			MimeType:    img.MimeType,
			FetchedAt:   img.FetchedAt.UnixMilli(),
		})
		if err != nil {
			service.log.Errorf("images stream: failed to send snapshot: %s", err)
			return status.Errorf(codes.Internal, "failed to send image")
		}
	}

	// Send an empty response to signal end-of-snapshot.
	if err := server.Send(&clientsapi.ImagesStreamResponse{}); err != nil {
		service.log.Errorf("images stream: failed to send snapshot end: %s", err)
		return status.Errorf(codes.Internal, "failed to send snapshot end")
	}

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-server.Context().Done():
			return status.Errorf(codes.Canceled, "context canceled")

		case <-ticker.C:
			// Keepalive heartbeat — empty response.
			if err := server.Send(&clientsapi.ImagesStreamResponse{}); err != nil {
				service.log.Errorf("images stream: failed to send keepalive: %s", err)
				return status.Errorf(codes.Internal, "failed to send keepalive")
			}

		case img := <-sub.Sub():
			if !isInFilter(img.DeviceID, req.DeviceIds) {
				continue
			}
			data, err := resizeForHint(img)
			if err != nil {
				service.log.Warnf("images stream: resize failed for %q: %s", img.DeviceID, err)
				data = img.Data
			}
			err = server.Send(&clientsapi.ImagesStreamResponse{
				DeviceId:    img.DeviceID,
				EndpointId:  img.EndpointID,
				ServiceId:   img.ServiceID,
				AttributeId: img.AttributeID,
				Data:        data,
				MimeType:    img.MimeType,
				FetchedAt:   img.FetchedAt.UnixMilli(),
			})
			if err != nil {
				service.log.Errorf("images stream: failed to send update: %s", err)
				return status.Errorf(codes.Internal, "failed to send image update")
			}
		}
	}
}

func (service *UserService) GetSettings(ctx context.Context, req *clientsapi.GetSettingsRequest) (*clientsapi.GetSettingsResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if service.settingsManager == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "settings manager not configured")
	}

	return &clientsapi.GetSettingsResponse{
		Settings: &clientsapi.Settings{
			InstanceName:     service.settingsManager.InstanceName(),
			ShowInstanceName: service.settingsManager.ShowInstanceName(),
		},
	}, nil
}

func (service *UserService) UpdateSettings(ctx context.Context, req *clientsapi.UpdateSettingsRequest) (*clientsapi.UpdateSettingsResponse, error) {
	claims := ctx.Value("claims").(*AccessTokenClaims)
	if claims == nil {
		return nil, status.Errorf(codes.PermissionDenied, "no claims in request")
	}
	if claims.Role != auth.AdminRole {
		return nil, status.Errorf(codes.PermissionDenied, "not allowed to update settings")
	}
	if service.settingsManager == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "settings manager not configured")
	}

	if req.InstanceName != nil {
		// Reject an unusable name before touching anything, so the caller gets
		// InvalidArgument rather than a failure part way through applying it.
		if _, err := config.ValidateInstanceName(req.GetInstanceName()); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%s", err)
		}
		if _, err := service.settingsManager.SetInstanceName(req.GetInstanceName()); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to set instance name: %s", err)
		}
	}

	if req.ShowInstanceName != nil {
		if err := service.settingsManager.SetShowInstanceName(req.GetShowInstanceName()); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to set show instance name: %s", err)
		}
	}

	return &clientsapi.UpdateSettingsResponse{
		Settings: &clientsapi.Settings{
			InstanceName:     service.settingsManager.InstanceName(),
			ShowInstanceName: service.settingsManager.ShowInstanceName(),
		},
	}, nil
}
