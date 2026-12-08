package history

import (
	"context"
	"slices"
	"time"

	"github.com/jimjibone/log"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/core"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	defaultMaxPoints = 1000
	maxMaxPoints     = 10000
	defaultLimit     = 100
	maxLimit         = 1000

	// maxQuerySeries bounds how many series one QuerySeries returns, so a
	// broad selector (the empty one matches everything) cannot make a
	// response that cannot be drawn or sent.
	maxQuerySeries = 500
)

// Zones is what the service needs of the zone manager: current membership,
// resolved at query time. *core.ZoneManager implements it.
type Zones interface {
	GetZone(zoneID string) *core.Zone
	GetZoneForEndpoint(deviceID, endpointID string) string
}

// Service implements clientsapi.HistoryServiceServer on a Store.
type Service struct {
	clientsapi.UnimplementedHistoryServiceServer
	log       *log.Context
	store     *Store
	zones     Zones
	retention Retention
	now       func() time.Time // Nil means time.Now.
}

// NewService returns the history service. retention is what the store is
// configured to keep, used to tell which resolutions reach back to a start
// time. zones may be nil, in which case zone selectors are refused.
func NewService(store *Store, zones Zones, retention Retention) *Service {
	return &Service{
		log:       log.NewContext(log.DefaultLogger, "history-service", log.DebugLevel),
		store:     store,
		zones:     zones,
		retention: retention,
	}
}

// DisabledService is registered in place of Service when history is turned off
// or its database could not be opened. The authorization policy names every
// HistoryService RPC, and the server refuses to start if one is not
// registered, so the service is always registered.
type DisabledService struct {
	clientsapi.UnimplementedHistoryServiceServer
}

var errDisabled = status.Error(codes.FailedPrecondition, "history is not available")

func (DisabledService) ListSeries(context.Context, *clientsapi.ListSeriesRequest) (*clientsapi.ListSeriesResponse, error) {
	return nil, errDisabled
}

func (DisabledService) QuerySeries(context.Context, *clientsapi.QuerySeriesRequest) (*clientsapi.QuerySeriesResponse, error) {
	return nil, errDisabled
}

func (DisabledService) QueryEvents(context.Context, *clientsapi.QueryEventsRequest) (*clientsapi.QueryEventsResponse, error) {
	return nil, errDisabled
}

func (DisabledService) QueryActions(context.Context, *clientsapi.QueryActionsRequest) (*clientsapi.QueryActionsResponse, error) {
	return nil, errDisabled
}

func (service *Service) clock() time.Time {
	if service.now != nil {
		return service.now()
	}
	return time.Now()
}

// fail turns a store error into a gRPC status.
func (service *Service) fail(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return status.FromContextError(ctxErr).Err()
	}
	service.log.Errorf("history query failed: %s", err)
	return status.Error(codes.Internal, "history query failed")
}

// resolved is a selector turned into what the store understands.
type resolved struct {
	filter SeriesFilter
	keep   func(deviceID, endpointID string) bool
	none   bool // The selector can match nothing.
}

// resolve checks a selector and resolves its zone to current membership.
func (service *Service) resolve(sel *clientsapi.HistorySelector) (resolved, error) {
	r := resolved{filter: SeriesFilter{
		DeviceIDs:    slices.Clone(sel.GetDeviceIds()),
		EndpointID:   sel.GetEndpointId(),
		ServiceTypes: sel.GetServiceTypes(),
		ServiceIDs:   sel.GetServiceIds(),
		AttributeIDs: sel.GetIds(),
	}}
	if sel.GetEndpointId() != "" && len(sel.GetDeviceIds()) != 1 {
		return r, status.Error(codes.InvalidArgument, "endpoint_id needs exactly one device_id")
	}
	if sel.GetZoneId() == "" {
		return r, nil
	}
	if service.zones == nil {
		return r, status.Error(codes.FailedPrecondition, "zones are not available")
	}
	zone := service.zones.GetZone(sel.GetZoneId())
	if zone == nil {
		return r, status.Error(codes.NotFound, "zone not found")
	}

	// The devices that may hold members: those in the zone, and those with an
	// endpoint moved into it from another zone. Which of their endpoints are
	// members is decided per endpoint below.
	candidates := slices.Clone(zone.DeviceIDs)
	for _, ref := range zone.Endpoints {
		if !slices.Contains(candidates, ref.DeviceID) {
			candidates = append(candidates, ref.DeviceID)
		}
	}
	if len(r.filter.DeviceIDs) > 0 {
		r.filter.DeviceIDs = slices.DeleteFunc(r.filter.DeviceIDs, func(id string) bool {
			return !slices.Contains(candidates, id)
		})
	} else {
		r.filter.DeviceIDs = candidates
	}
	if len(r.filter.DeviceIDs) == 0 {
		r.none = true
	}
	zoneID := zone.ZoneID
	// An endpoint override moves that endpoint out of its device's zone, so
	// the device being in the zone is not enough.
	r.keep = func(deviceID, endpointID string) bool {
		return service.zones.GetZoneForEndpoint(deviceID, endpointID) == zoneID
	}
	return r, nil
}

// findSeries returns the series matching any of the selectors, ordered by key
// and without duplicates.
func (service *Service) findSeries(ctx context.Context, selectors []*clientsapi.HistorySelector) ([]SeriesRow, error) {
	if len(selectors) == 0 {
		selectors = []*clientsapi.HistorySelector{{}}
	}
	seen := make(map[int64]bool)
	var out []SeriesRow
	for _, sel := range selectors {
		r, err := service.resolve(sel)
		if err != nil {
			return nil, err
		}
		if r.none {
			continue
		}
		rows, err := service.store.FindSeries(ctx, r.filter, r.keep)
		if err != nil {
			return nil, service.fail(ctx, err)
		}
		for _, row := range rows {
			if !seen[row.ID] {
				seen[row.ID] = true
				out = append(out, row)
			}
		}
	}
	if len(selectors) > 1 {
		slices.SortFunc(out, func(a, b SeriesRow) int {
			switch {
			case a.DeviceID != b.DeviceID:
				return compareStrings(a.DeviceID, b.DeviceID)
			case a.EndpointID != b.EndpointID:
				return compareStrings(a.EndpointID, b.EndpointID)
			case a.ServiceID != b.ServiceID:
				return compareStrings(a.ServiceID, b.ServiceID)
			}
			return compareStrings(a.AttributeID, b.AttributeID)
		})
	}
	return out, nil
}

func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func (service *Service) info(ctx context.Context, row SeriesRow) (*clientsapi.HistorySeriesInfo, error) {
	first, last, err := service.store.SeriesSpan(ctx, row)
	if err != nil {
		return nil, service.fail(ctx, err)
	}
	return &clientsapi.HistorySeriesInfo{
		Key: &clientsapi.HistorySeriesKey{
			DeviceId:    row.DeviceID,
			EndpointId:  row.EndpointID,
			ServiceId:   row.ServiceID,
			AttributeId: row.AttributeID,
		},
		ServiceType: row.ServiceType,
		Kind:        row.Kind,
		Unit:        row.Unit,
		FirstMs:     first,
		LastMs:      last,
	}, nil
}

// ListSeries lists the recorded series matching the selector.
func (service *Service) ListSeries(ctx context.Context, req *clientsapi.ListSeriesRequest) (*clientsapi.ListSeriesResponse, error) {
	rows, err := service.findSeries(ctx, []*clientsapi.HistorySelector{req.GetSelector()})
	if err != nil {
		return nil, err
	}
	res := &clientsapi.ListSeriesResponse{}
	for _, row := range rows {
		info, err := service.info(ctx, row)
		if err != nil {
			return nil, err
		}
		res.Series = append(res.Series, info)
	}
	return res, nil
}

// bucketSteps are the bucket sizes a query may use. From a minute up each is a
// multiple of the minute or hour rollup period it is built from.
var bucketSteps = []int64{
	1_000, 2_000, 5_000, 10_000, 15_000, 30_000,
	minuteMs, 2 * minuteMs, 5 * minuteMs, 10 * minuteMs, 15 * minuteMs, 30 * minuteMs,
	hourMs, 2 * hourMs, 3 * hourMs, 6 * hourMs, 12 * hourMs,
	24 * hourMs, 2 * 24 * hourMs, 7 * 24 * hourMs, 14 * 24 * hourMs, 28 * 24 * hourMs,
}

// niceBucket rounds a bucket size up to the next of bucketSteps (or a whole
// number of the largest).
func niceBucket(ms int64) int64 {
	for _, s := range bucketSteps {
		if ms <= s {
			return s
		}
	}
	top := bucketSteps[len(bucketSteps)-1]
	return (ms + top - 1) / top * top
}

// chooseTier picks the resolution for a query: the finest that gives no more
// than the wanted points over the span and that still reaches back to start.
func (service *Service) chooseTier(start, bucketMs int64) (Tier, clientsapi.HistoryResolution) {
	now := service.clock().UnixMilli()
	covers := func(keep time.Duration) bool {
		return keep <= 0 || start >= now-keep.Milliseconds()
	}
	switch {
	case bucketMs < minuteMs && covers(service.retention.Raw):
		return TierRaw, clientsapi.HistoryResolution_HISTORY_RESOLUTION_RAW
	case bucketMs < hourMs && covers(service.retention.Rollup1m):
		return TierMinute, clientsapi.HistoryResolution_HISTORY_RESOLUTION_MINUTE
	}
	return TierHour, clientsapi.HistoryResolution_HISTORY_RESOLUTION_HOUR
}

// QuerySeries returns the values of the matching series over the range.
func (service *Service) QuerySeries(ctx context.Context, req *clientsapi.QuerySeriesRequest) (*clientsapi.QuerySeriesResponse, error) {
	start, end := req.GetStartMs(), req.GetEndMs()
	if end == 0 {
		end = service.clock().UnixMilli()
	}
	if start <= 0 {
		return nil, status.Error(codes.InvalidArgument, "start_ms required")
	}
	if end <= start {
		return nil, status.Error(codes.InvalidArgument, "end_ms must be after start_ms")
	}
	maxPoints := int64(req.GetMaxPoints())
	if maxPoints == 0 {
		maxPoints = defaultMaxPoints
	}
	maxPoints = min(max(maxPoints, 2), maxMaxPoints)

	series, err := service.findSeries(ctx, req.GetSelectors())
	if err != nil {
		return nil, err
	}
	if len(series) > maxQuerySeries {
		return nil, status.Errorf(codes.InvalidArgument, "selectors match %d series, at most %d can be queried at once", len(series), maxQuerySeries)
	}

	// The target bucket is the span over the points wanted, rounded up to a
	// standard step. Buckets are aligned to multiples of their size (not to
	// start), so a live chart whose start moves on every refresh keeps the
	// same bucket edges and its history does not reshuffle. Two points are
	// kept back: the value carried in at the start, and the partial bucket
	// the start falls in.
	span := end - start
	bucket := niceBucket((span + maxPoints - 3) / max(maxPoints-2, 1))
	tier, resolution := service.chooseTier(start, bucket)

	gaps, err := service.store.Gaps(ctx, start, end)
	if err != nil {
		return nil, service.fail(ctx, err)
	}
	res := &clientsapi.QuerySeriesResponse{Resolution: resolution}
	for _, g := range gaps {
		res.Gaps = append(res.Gaps, &clientsapi.HistoryGap{StartMs: max(g.StartMs, start), EndMs: min(g.EndMs, end)})
	}
	gaps = clipGaps(gaps, start, end)

	for _, row := range series {
		info, err := service.info(ctx, row)
		if err != nil {
			return nil, err
		}
		out := &clientsapi.HistorySeries{Info: info}
		if row.Kind == clientsapi.HistorySeriesKind_HISTORY_SERIES_KIND_STATE {
			changes, err := service.store.QueryStates(ctx, row.ID, start, end)
			if err != nil {
				return nil, service.fail(ctx, err)
			}
			states := &clientsapi.HistoryStates{}
			for _, c := range changes {
				states.TsMs = append(states.TsMs, c.TsMs)
				states.Values = append(states.Values, c.Value)
			}
			out.States = states
		} else {
			result, err := service.store.QueryNumeric(ctx, NumericQuery{
				Series: row, Tier: tier, StartMs: start, EndMs: end,
				MaxPoint: int(maxPoints), BucketMs: bucket, Gaps: gaps,
			})
			if err != nil {
				return nil, service.fail(ctx, err)
			}
			out.Numeric = numericPb(result.Rows, row.Kind == clientsapi.HistorySeriesKind_HISTORY_SERIES_KIND_COUNTER)
			out.Numeric.BucketMs = result.BucketMs
		}
		res.Series = append(res.Series, out)
	}
	return res, nil
}

func clipGaps(gaps []Gap, start, end int64) []Gap {
	out := make([]Gap, 0, len(gaps))
	for _, g := range gaps {
		out = append(out, Gap{StartMs: max(g.StartMs, start), EndMs: min(g.EndMs, end)})
	}
	return out
}

func numericPb(rows []rollupRow, counter bool) *clientsapi.HistoryNumeric {
	n := &clientsapi.HistoryNumeric{}
	for _, r := range rows {
		n.TsMs = append(n.TsMs, r.ts)
		n.Mean = append(n.Mean, r.mean)
		n.Min = append(n.Min, r.min)
		n.Max = append(n.Max, r.max)
		n.Last = append(n.Last, r.last)
		if counter {
			n.Increase = append(n.Increase, r.increase)
		}
	}
	return n
}

// recordFilter builds the filter of an events or actions query.
func (service *Service) recordFilter(sel *clientsapi.HistorySelector, startMs, endMs int64, limit uint32, token string, events bool) (RecordFilter, resolved, error) {
	r, err := service.resolve(sel)
	if err != nil {
		return RecordFilter{}, r, err
	}
	if startMs < 0 || endMs < 0 || (endMs != 0 && endMs < startMs) {
		return RecordFilter{}, r, status.Error(codes.InvalidArgument, "invalid time range")
	}
	after, err := ParseToken(token)
	if err != nil {
		return RecordFilter{}, r, status.Error(codes.InvalidArgument, err.Error())
	}
	n := int(limit)
	if n == 0 {
		n = defaultLimit
	}
	f := RecordFilter{
		DeviceIDs:    r.filter.DeviceIDs,
		EndpointID:   r.filter.EndpointID,
		ServiceTypes: r.filter.ServiceTypes,
		ServiceIDs:   r.filter.ServiceIDs,
		StartMs:      startMs,
		EndMs:        endMs,
		Limit:        min(n, maxLimit),
		After:        after,
	}
	if events {
		f.EventIDs = sel.GetIds()
	}
	return f, r, nil
}

// QueryEvents returns recorded events, newest first.
func (service *Service) QueryEvents(ctx context.Context, req *clientsapi.QueryEventsRequest) (*clientsapi.QueryEventsResponse, error) {
	f, r, err := service.recordFilter(req.GetSelector(), req.GetStartMs(), req.GetEndMs(), req.GetLimit(), req.GetPageToken(), true)
	if err != nil {
		return nil, err
	}
	res := &clientsapi.QueryEventsResponse{}
	if r.none {
		return res, nil
	}
	records, next, err := service.store.QueryEvents(ctx, f, r.keep)
	if err != nil {
		return nil, service.fail(ctx, err)
	}
	for _, rec := range records {
		ev := &clientsapi.HistoryEvent{
			TsMs:        rec.TsMs,
			DeviceId:    rec.DeviceID,
			EndpointId:  rec.EndpointID,
			ServiceId:   rec.ServiceID,
			ServiceType: rec.ServiceType,
			EventId:     rec.EventID,
		}
		var fields clientsapi.Event
		if err := proto.Unmarshal(rec.Fields, &fields); err != nil {
			service.log.Warnf("event %d has unreadable fields: %s", rec.ID, err)
		} else {
			ev.Fields = fields.GetFields()
		}
		res.Events = append(res.Events, ev)
	}
	if next != nil {
		res.NextPageToken = next.Token()
	}
	return res, nil
}

// QueryActions returns recorded actions, newest first.
func (service *Service) QueryActions(ctx context.Context, req *clientsapi.QueryActionsRequest) (*clientsapi.QueryActionsResponse, error) {
	f, r, err := service.recordFilter(req.GetSelector(), req.GetStartMs(), req.GetEndMs(), req.GetLimit(), req.GetPageToken(), false)
	if err != nil {
		return nil, err
	}
	res := &clientsapi.QueryActionsResponse{}
	if r.none {
		return res, nil
	}
	records, next, err := service.store.QueryActions(ctx, f, r.keep)
	if err != nil {
		return nil, service.fail(ctx, err)
	}
	for _, rec := range records {
		action := &clientsapi.HistoryAction{
			TsMs:       rec.TsMs,
			ActionId:   rec.ActionID,
			Origin:     rec.Origin,
			OriginName: rec.OriginName,
			DeviceId:   rec.DeviceID,
			EndpointId: rec.EndpointID,
			ServiceId:  rec.ServiceID,
			Status:     rec.Status,
			Details:    rec.Details,
			DoneMs:     rec.DoneMs,
		}
		var request clientsapi.ActionRequest
		if err := proto.Unmarshal(rec.Request, &request); err != nil {
			service.log.Warnf("action %d has an unreadable request: %s", rec.ID, err)
		}
		switch a := request.GetAction().(type) {
		case *clientsapi.ActionRequest_Write:
			action.Action = &clientsapi.HistoryAction_Write{Write: a.Write}
		case *clientsapi.ActionRequest_Command:
			action.Action = &clientsapi.HistoryAction_Command{Command: a.Command}
		}
		res.Actions = append(res.Actions, action)
	}
	if next != nil {
		res.NextPageToken = next.Token()
	}
	return res, nil
}
