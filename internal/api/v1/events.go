package v1

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/gin-gonic/gin"
	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	domainevents "github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/rest/middleware"
	"github.com/flexprice/flexprice/internal/types"
)

type EventsHandler struct {
	eventService                 service.EventService
	rawEventsReprocessingService service.RawEventsReprocessingService
	rawEventConsumptionService   service.RawEventConsumptionService
	meterUsageService            service.MeterUsageService
	eventDeletionService         service.EventDeletionService
	config                       *config.Configuration
	log                          *logger.Logger
}

func NewEventsHandler(eventService service.EventService, rawEventsReprocessingService service.RawEventsReprocessingService, rawEventConsumptionService service.RawEventConsumptionService, meterUsageService service.MeterUsageService, eventDeletionService service.EventDeletionService, config *config.Configuration, log *logger.Logger) *EventsHandler {
	return &EventsHandler{
		eventService:                 eventService,
		rawEventsReprocessingService: rawEventsReprocessingService,
		rawEventConsumptionService:   rawEventConsumptionService,
		meterUsageService:            meterUsageService,
		eventDeletionService:         eventDeletionService,
		config:                       config,
		log:                          log,
	}
}

// @Summary Ingest event
// @ID ingestEvent
// @Description Use when sending a single usage event from your app (e.g. one API call or one GB stored). Events are processed asynchronously; returns 202 with event_id.
// @Tags Events
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param event body dto.IngestEventRequest true "Event data"
// @Success 202 {object} map[string]string "message:Event accepted for processing"
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Failure 503 {object} ierr.ErrorResponse "May be accepted; assign event_id before the first request and reuse it on retry"
// @Router /events [post]
func (h *EventsHandler) IngestEvent(c *gin.Context) {
	ctx := c.Request.Context()
	var req dto.IngestEventRequest
	if err := middleware.BindJSONWithLimit(c, &req); err != nil {
		if isRequestBodyTooLarge(err) {
			c.Error(errRequestBodyTooLarge())
			return
		}
		h.log.Error(c.Request.Context(), "Failed to bind JSON", "error", err)
		c.Error(ierr.NewError("invalid request payload").
			WithHint("Invalid request payload").
			Mark(ierr.ErrValidation))
		return
	}

	if err := req.Validate(); err != nil {
		c.Error(err)
		return
	}

	err := h.eventService.CreateEvent(ctx, &req)
	if err != nil {
		h.log.Error(c.Request.Context(), "Failed to ingest event", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusAccepted, gin.H{"message": "Event accepted for processing", "event_id": req.EventID})
}

// @Summary Bulk ingest events
// @ID ingestEventsBulk
// @Description Use when batching usage events (e.g. backfill or high-volume ingestion). More efficient than single event calls; returns 202 when accepted.
// @Tags Events
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param event body dto.BulkIngestEventRequest true "Event data"
// @Success 202 {object} map[string]string "message:Event accepted for processing"
// @Failure 400 {object} ierr.ErrorResponse "Invalid request or oversize event; others may be accepted"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Failure 503 {object} ierr.ErrorResponse "May be partly accepted; assign event_id to every event before the first request and reuse those IDs on retry"
// @Router /events/bulk [post]
func (h *EventsHandler) BulkIngestEvent(c *gin.Context) {
	ctx := c.Request.Context()
	var req dto.BulkIngestEventRequest
	if err := middleware.BindJSONWithLimit(c, &req); err != nil {
		if isRequestBodyTooLarge(err) {
			c.Error(errRequestBodyTooLarge())
			return
		}
		h.log.Error(c.Request.Context(), "Failed to bind JSON", "error", err)
		c.Error(ierr.WithError(err).
			WithHint("Invalid request payload").
			Mark(ierr.ErrValidation))
		return
	}

	if err := req.Validate(); err != nil {
		c.Error(err)
		return
	}

	err := h.eventService.BulkCreateEvents(ctx, &req)
	if err != nil {
		h.log.Error(c.Request.Context(), "Failed to bulk ingest events", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusAccepted, gin.H{"message": "Events accepted for processing"})
}

// isRequestBodyTooLarge reports whether a bind error was caused by the ingestion
// body cap (middleware.MaxEventIngestionBodyBytes) rather than malformed JSON.
// MaxBytesReader truncates the stream, so the decoder surfaces this wrapped
// behind an unmarshal error — without the check an oversized batch would be
// reported to the caller as invalid JSON.
func isRequestBodyTooLarge(err error) bool {
	var maxErr *http.MaxBytesError
	return errors.As(err, &maxErr)
}

func errRequestBodyTooLarge() error {
	return ierr.NewError("request body too large").
		WithHint("Request body exceeds the maximum size; split the batch into smaller requests").
		Mark(ierr.ErrValidation)
}

// BulkIngestRawEvent publishes a batch of raw Bento-format event payloads directly to the
// raw_events Kafka topic (POST /v1/events/raw/bulk). Intentionally excluded from Swagger/SDK
// — this is an internal endpoint for testing and backfills, not part of the public API.
func (h *EventsHandler) BulkIngestRawEvent(c *gin.Context) {
	ctx := c.Request.Context()
	var req dto.BulkIngestRawEventRequest
	if err := middleware.BindJSONWithLimit(c, &req); err != nil {
		if isRequestBodyTooLarge(err) {
			c.Error(errRequestBodyTooLarge())
			return
		}
		h.log.Error(c.Request.Context(), "Failed to bind JSON", "error", err)
		c.Error(ierr.WithError(err).
			WithHint("Invalid request payload").
			Mark(ierr.ErrValidation))
		return
	}

	if err := req.Validate(); err != nil {
		c.Error(err)
		return
	}

	if err := h.rawEventConsumptionService.BulkIngestRawEvents(ctx, req.Events); err != nil {
		h.log.Error(c.Request.Context(), "Failed to bulk ingest raw events", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusAccepted, gin.H{
		"message":    "Raw events accepted for processing",
		"batch_size": len(req.Events),
	})
}

// @Summary Get usage by meter
// @ID getUsageByMeter
// @Description Deprecated: use POST /meter-usage/query or POST /events/analytics instead.
// @Description Use when showing usage for a specific meter (e.g. dashboard or overage check). Supports time range, filters, and grouping by customer or subscription.
// @Deprecated true
// @Tags Events
// @x-scope "read"
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param request body dto.GetUsageByMeterRequest true "Request body"
// @Success 200 {object} dto.GetUsageResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 404 {object} ierr.ErrorResponse "Resource not found"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /events/usage/meter [post]
func (h *EventsHandler) GetUsageByMeter(c *gin.Context) {
	ctx := c.Request.Context()
	var err error

	var req dto.GetUsageByMeterRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Please check the request payload").
			Mark(ierr.ErrValidation))
		return
	}

	req.StartTime, req.EndTime, err = validateStartAndEndTime(req.StartTime, req.EndTime)
	if err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Please check the request payload").
			Mark(ierr.ErrValidation))
		return
	}

	result, err := h.eventService.GetUsageByMeter(ctx, &req)
	if err != nil {
		c.Error(err)
		return
	}

	response := dto.FromAggregationResult(result)
	c.JSON(http.StatusOK, response)
}

// @Summary Get usage statistics
// @ID getUsageStatistics
// @Description Deprecated: use POST /meter-usage/query or POST /events/analytics instead.
// @Description Use when building usage reports or dashboards across events. Supports filters and grouping; defaults to last 7 days if no range provided.
// @Deprecated true
// @Tags Events
// @x-scope "read"
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param request body dto.GetUsageRequest true "Request body"
// @Success 200 {object} dto.GetUsageResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /events/usage [post]
func (h *EventsHandler) GetUsage(c *gin.Context) {
	ctx := c.Request.Context()
	var err error

	var req dto.GetUsageRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Please check the request payload").
			Mark(ierr.ErrValidation))
		return
	}

	req.StartTime, req.EndTime, err = validateStartAndEndTime(req.StartTime, req.EndTime)
	if err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Please check the request payload").
			Mark(ierr.ErrValidation))
		return
	}

	result, err := h.eventService.GetUsage(ctx, &req)
	if err != nil {
		c.Error(err)
		return
	}

	response := dto.FromAggregationResult(result)
	c.JSON(http.StatusOK, response)
}

func (h *EventsHandler) GetEvents(c *gin.Context) {
	ctx := c.Request.Context()
	externalCustomerID := c.Query("external_customer_id")
	eventName := c.Query("event_name")
	startTimeStr := c.Query("start_time")
	endTimeStr := c.Query("end_time")
	iterFirstKey := c.Query("iter_first_key")
	iterLastKey := c.Query("iter_last_key")
	eventID := c.Query("event_id")
	propertyFiltersStr := c.Query("property_filters")
	source := c.Query("source")
	sort := c.Query("sort")
	order := c.Query("order")

	// Parse property filters from query string (format: key1:value1,value2;key2:value3)
	propertyFilters := make(map[string][]string)
	if propertyFiltersStr != "" {
		filterGroups := strings.Split(propertyFiltersStr, ";")
		for _, group := range filterGroups {
			parts := strings.Split(group, ":")
			if len(parts) == 2 {
				key := parts[0]
				values := strings.Split(parts[1], ",")
				propertyFilters[key] = values
			}
		}
	}

	// Parse pagination parameters
	pageSize := 50
	if size := c.Query("page_size"); size != "" {
		if parsed, err := strconv.Atoi(size); err == nil {
			if parsed > 0 && parsed <= 50 {
				pageSize = parsed
			}
		}
	}

	offset := 0
	if offsetStr := c.Query("offset"); offsetStr != "" {
		if parsed, err := strconv.Atoi(offsetStr); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	// Parse count_total parameter
	countTotal := false
	if countTotalStr := c.Query("count_total"); countTotalStr != "" {
		if parsed, err := strconv.ParseBool(countTotalStr); err == nil {
			countTotal = parsed
		}
	}

	startTime, endTime, err := parseStartAndEndTime(startTimeStr, endTimeStr)
	if err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Please check the request payload").
			Mark(ierr.ErrValidation))
		return
	}

	events, err := h.eventService.GetEvents(ctx, &dto.GetEventsRequest{
		ExternalCustomerID: externalCustomerID,
		EventName:          eventName,
		EventID:            eventID,
		StartTime:          startTime,
		EndTime:            endTime,
		PageSize:           pageSize,
		IterFirstKey:       iterFirstKey,
		IterLastKey:        iterLastKey,
		PropertyFilters:    propertyFilters,
		Offset:             offset,
		CountTotal:         countTotal,
		Source:             source,
		Sort:               lo.Ternary(sort != "", &sort, nil),
		Order:              lo.Ternary(order != "", &order, nil),
	})
	if err != nil {
		h.log.Error(c.Request.Context(), "Failed to get events", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, events)
}

// @Summary List raw events
// @ID listRawEvents
// @Description Use when debugging ingestion or exporting raw event data (e.g. support or audit). Returns a paginated list; supports time range and sorting.
// @Tags Events
// @x-scope "read"
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param request body dto.GetEventsRequest true "Request body"
// @Success 200 {object} dto.GetEventsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /events/query [post]
func (h *EventsHandler) QueryEvents(c *gin.Context) {
	ctx := c.Request.Context()
	var err error

	var req dto.GetEventsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Please check the request payload").
			Mark(ierr.ErrValidation))
		return
	}

	req.StartTime, req.EndTime, err = validateStartAndEndTime(req.StartTime, req.EndTime)
	if err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Please check the request payload").
			Mark(ierr.ErrValidation))
		return
	}

	events, err := h.eventService.GetEvents(ctx, &req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, events)
}

// @Summary Get usage analytics
// @ID getUsageAnalytics
// @Description Use when building analytics views (e.g. usage by feature or customer over time). Supports filtering, grouping, and time-series breakdown.
// @Description Groups and regular-meter time-series points contain usage-proportional cost allocations, not independently priced charges.
// @Description Source/property filters return the unfiltered usage charge for the same time range multiplied by filtered quantity / full quantity; groups split that filtered share. Filtered costs exclude commitments and true-up.
// @Description When full quantity is zero, no proportional rate is defined; costs retain direct per-group/per-bucket pricing.
// @Description Analytics are eventually consistent: concurrent ingestion or late events can make filtered allocations approximate across separate reads. These allocations are not an invoice preview.
// @Description For non-additive meters such as MAX, quantities use the meter's aggregation, so individual group shares can change when filtering or grouping changes.
// @Tags Events
// @x-scope "read"
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param request body dto.GetUsageAnalyticsRequest true "Request body"
// @Success 200 {object} dto.GetUsageAnalyticsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /events/analytics [post]
func (h *EventsHandler) GetUsageAnalytics(c *gin.Context) {
	ctx := c.Request.Context()
	var err error

	var req dto.GetUsageAnalyticsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Please check the request payload").
			Mark(ierr.ErrValidation))
		return
	}

	req.StartTime, req.EndTime, err = validateStartAndEndTime(req.StartTime, req.EndTime)
	if err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Please check the request payload").
			Mark(ierr.ErrValidation))
		return
	}

	params := &domainevents.MeterUsageDetailedAnalyticsParams{
		TenantID:            types.GetTenantID(ctx),
		EnvironmentID:       types.GetEnvironmentID(ctx),
		ExternalCustomerID:  req.ExternalCustomerID,
		ExternalCustomerIDs: req.ExternalCustomerIDs,
		FeatureIDs:          req.FeatureIDs,
		StartTime:           req.StartTime,
		EndTime:             req.EndTime,
		GroupBy:             req.GroupBy,
		PropertyFilters:     req.PropertyFilters,
		Sources:             req.Sources,
		WindowSize:          req.WindowSize,
		Expand:              req.Expand,
		IncludeChildren:     req.IncludeChildren,
		BreakdownBucket:     req.BreakdownBucket,
	}
	response, err := h.meterUsageService.GetDetailedAnalytics(ctx, params)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

// eventLookupDefaultLookback bounds the event lookup's events-table read when no window is given.
const eventLookupDefaultLookback = 14 * 24 * time.Hour

func parseEventLookupWindow(startTimeStr, endTimeStr string) (domainevents.TimeRange, error) {
	window := domainevents.TimeRange{End: clock.Now()}
	var err error
	if endTimeStr != "" {
		if window.End, err = time.Parse(time.RFC3339, endTimeStr); err != nil {
			return domainevents.TimeRange{}, err
		}
	}
	window.Start = window.End.Add(-eventLookupDefaultLookback)
	if startTimeStr != "" {
		if window.Start, err = time.Parse(time.RFC3339, startTimeStr); err != nil {
			return domainevents.TimeRange{}, err
		}
	}
	if !window.End.After(window.Start) {
		return domainevents.TimeRange{}, errors.New("end time must be after start time")
	}
	return window, nil
}

func parseStartAndEndTime(startTimeStr, endTimeStr string) (time.Time, time.Time, error) {
	var startTime time.Time
	var endTime time.Time
	var err error

	if startTimeStr != "" {
		startTime, err = time.Parse(time.RFC3339, startTimeStr)
		if err != nil {
			return time.Time{}, time.Time{}, err
		}
	}

	if endTimeStr != "" {
		endTime, err = time.Parse(time.RFC3339, endTimeStr)
		if err != nil {
			return time.Time{}, time.Time{}, err
		}
	}

	return validateStartAndEndTime(startTime, endTime)
}

func validateStartAndEndTime(startTime, endTime time.Time) (time.Time, time.Time, error) {
	if endTime.IsZero() {
		endTime = clock.Now()
	}

	if startTime.IsZero() {
		startTime = endTime.AddDate(0, 0, -7)
	}

	if endTime.Before(startTime) {
		return time.Time{}, time.Time{}, errors.New("end time must be after start time")
	}

	// Ensure times are in UTC
	startTime = startTime.UTC()
	endTime = endTime.UTC()

	return startTime, endTime, nil
}

// @Summary Get event
// @ID getEvent
// @Description Use when debugging a specific event (e.g. why it failed or how it was aggregated). Reads the meter-usage pipeline; includes processing status and step-by-step debug tracker when unprocessed. Uses ?id= query param because event IDs can contain "/".
// @Tags Events
// @Produce json
// @Security ApiKeyAuth
// @Param id query string true "Event ID"
// @Param external_customer_id query string true "External customer ID the event was ingested with"
// @Param start_time query string false "Start of the event timestamp window (RFC3339); defaults to 14 days before end_time"
// @Param end_time query string false "End of the event timestamp window (RFC3339); defaults to now"
// @Success 200 {object} dto.GetEventByIDResponse
// @Failure 400 {object} ierr.ErrorResponse "Missing event ID or external customer ID"
// @Failure 404 {object} ierr.ErrorResponse
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /events/lookup [get]
func (h *EventsHandler) GetEventByID(c *gin.Context) {
	ctx := c.Request.Context()
	// Prefer ?id= (avoids "/" collisions in event IDs); fall back to legacy /events/:id path param.
	eventID := c.Query("id")
	if eventID == "" {
		eventID = c.Param("id")
	}
	if eventID == "" {
		c.Error(ierr.NewError("event ID is required").
			WithHint("Please provide a valid event ID").
			Mark(ierr.ErrValidation))
		return
	}
	externalCustomerID := c.Query("external_customer_id")
	if externalCustomerID == "" {
		c.Error(ierr.NewError("external_customer_id is required").
			WithHint("Please provide the external customer ID the event was ingested with").
			Mark(ierr.ErrValidation))
		return
	}
	window, err := parseEventLookupWindow(c.Query("start_time"), c.Query("end_time"))
	if err != nil {
		c.Error(ierr.WithError(err).
			WithHint("start_time and end_time must be RFC3339 with end_time after start_time").
			Mark(ierr.ErrValidation))
		return
	}
	response, err := h.meterUsageService.DebugEvent(ctx, externalCustomerID, eventID, window)
	if err != nil {
		h.log.Error(ctx, "Failed to debug event", "error", err, "event_id", eventID, "external_customer_id", externalCustomerID)
		c.Error(err)
		return
	}
	c.JSON(http.StatusOK, response)
}

func (h *EventsHandler) GetMonitoringData(c *gin.Context) {
	ctx := c.Request.Context()

	var req dto.GetMonitoringDataRequest
	if err := c.ShouldBindQuery(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Please check the query parameters").
			Mark(ierr.ErrValidation))
		return
	}

	// Call the service to get monitoring data
	response, err := h.eventService.GetMonitoringData(ctx, &req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

func (h *EventsHandler) ReprocessRawEvents(c *gin.Context) {
	ctx := c.Request.Context()
	var req dto.ReprocessRawEventsRequest

	if err := c.ShouldBindJSON(&req); err != nil {
		h.log.Error(c.Request.Context(), "Failed to bind JSON", "error", err)
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	if err := req.Validate(); err != nil {
		h.log.Error(c.Request.Context(), "Failed to validate request", "error", err)
		c.Error(err)
		return
	}

	result, err := h.rawEventsReprocessingService.TriggerReprocessRawEventsWorkflow(ctx, &service.ReprocessRawEventsRequest{
		ExternalCustomerIDs: req.ExternalCustomerIDs,
		EventNames:          req.EventNames,
		StartDate:           req.StartDate,
		EndDate:             req.EndDate,
		BatchSize:           req.BatchSize,
		EventIDs:            req.EventIDs,
		UseUnprocessed:      false,
	})
	if err != nil {
		h.log.Error(c.Request.Context(), "Failed to trigger reprocess raw events workflow", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, result)
}

func (h *EventsHandler) ReprocessUnprocessedRawEvents(c *gin.Context) {
	ctx := c.Request.Context()
	var req dto.ReprocessRawEventsRequest

	if err := c.ShouldBindJSON(&req); err != nil {
		h.log.Error(c.Request.Context(), "Failed to bind JSON", "error", err)
		c.Error(ierr.WithError(err).
			WithHint("Invalid request format").
			Mark(ierr.ErrValidation))
		return
	}

	if err := req.Validate(); err != nil {
		h.log.Error(c.Request.Context(), "Failed to validate request", "error", err)
		c.Error(err)
		return
	}

	result, err := h.rawEventsReprocessingService.TriggerReprocessRawEventsWorkflow(ctx, &service.ReprocessRawEventsRequest{
		ExternalCustomerIDs: req.ExternalCustomerIDs,
		EventNames:          req.EventNames,
		StartDate:           req.StartDate,
		EndDate:             req.EndDate,
		BatchSize:           req.BatchSize,
		EventIDs:            req.EventIDs,
		UseUnprocessed:      true,
	})
	if err != nil {
		h.log.Error(c.Request.Context(), "Failed to trigger reprocess unprocessed raw events workflow", "error", err)
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, result)
}

// @Summary Delete events
// @ID deleteEvents
// @Description Hard-deletes ingested events and the meter usage they produced for the named customers and period, optionally narrowed by feature or by exact event id. Irreversible. The deletion is asynchronous: a 202 only means the request was accepted and queued, and a schedule that runs every 30 minutes picks it up; pickup can take longer behind other requests. Poll GET /events/delete/{request_id} for the outcome. Synchronous refusals are an invalid request, a marketplace customer, an already invoiced period, a manually edited draft invoice in the period, a deletion already in progress, and replicated ClickHouse. A request with more than 1,000,000 events (TOO_MANY_EVENTS) or an event shared with a meter outside the request (MULTIPLE_METERS_PER_EVENT) is accepted, then surfaces as FAILED with a failure_reason.
// @Tags Events
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @x-scope "delete"
// @Param request body dto.DeleteEventsRequest true "Deletion scope"
// @Success 202 {object} dto.DeleteEventsResponse
// @Failure 400 {object} ierr.ErrorResponse "Invalid request, or a synchronous guard refused it (marketplace customer, invoiced period, manually edited draft, replicated ClickHouse)"
// @Failure 403 {object} ierr.ErrorResponse "Caller lacks the capability, or is a service account"
// @Failure 409 {object} ierr.ErrorResponse "A deletion is already in progress for a customer in this request"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /events/delete [post]
func (h *EventsHandler) DeleteEvents(c *gin.Context) {
	var req dto.DeleteEventsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid request payload").
			Mark(ierr.ErrValidation))
		return
	}

	response, err := h.eventDeletionService.Delete(c.Request.Context(), &req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusAccepted, response)
}

// @Summary Get event deletion status
// @ID getEventDeletion
// @Description Returns the progress of an event deletion request. A new request stays DELETING at step WAITING until a scheduled run picks it up. Runs start every 30 minutes; pickup can take longer behind other requests. A FAILED request carries a failure_reason: TOO_MANY_EVENTS or MULTIPLE_METERS_PER_EVENT. A DELETING request with a last_error is skipped by the schedule until it is retried.
// @Tags Events
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param request_id path string true "Deletion request id"
// @Success 200 {object} dto.EventDeletionStatusResponse
// @Failure 403 {object} ierr.ErrorResponse "Caller lacks the capability, or is a service account"
// @Failure 404 {object} ierr.ErrorResponse "No deletion request with this id"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /events/delete/{request_id} [get]
func (h *EventsHandler) GetEventDeletion(c *gin.Context) {
	response, err := h.eventDeletionService.Get(c.Request.Context(), c.Param("request_id"))
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

// @Summary List event deletions
// @ID listEventDeletions
// @Description Lists event deletion requests of the current environment, newest first, one item per request. A bulk request across several customers is one item.
// @Tags Events
// @Produce json
// @Security ApiKeyAuth
// @x-scope "read"
// @Param status query string false "Filter by status" Enums(DELETING, COMPLETED, FAILED)
// @Param external_customer_id query string false "Requests that include this customer"
// @Param feature_ids query []string false "Requests scoped to any of these features (max 100)" collectionFormat(multi)
// @Param start_time query string false "Requests started at or after this time (RFC3339)"
// @Param end_time query string false "Requests started before this time (RFC3339)"
// @Param limit query int false "Page size (default 50, max 100)"
// @Param offset query int false "Page offset"
// @Success 200 {object} types.ListResponse[dto.EventDeletionStatusResponse]
// @Failure 400 {object} ierr.ErrorResponse "Invalid filter"
// @Failure 403 {object} ierr.ErrorResponse "Caller lacks the capability, or is a service account"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /events/delete [get]
func (h *EventsHandler) ListEventDeletions(c *gin.Context) {
	var req dto.ListEventDeletionsRequest
	if err := c.ShouldBindQuery(&req); err != nil {
		c.Error(ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation))
		return
	}

	response, err := h.eventDeletionService.List(c.Request.Context(), &req)
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusOK, response)
}

// @Summary Retry event deletion
// @ID retryEventDeletion
// @Description Requeues a deletion request that is still deleting and recorded a failure (last_error). It clears the failure; a later scheduled run picks it up. A request without a recorded failure is already queued for the next scheduled run; poll GET /events/delete/{request_id} for status. A Phase 1 request that predates retry support is refused with 400; it is closed automatically after an hour, then resubmit the deletion.
// @Tags Events
// @Produce json
// @Security ApiKeyAuth
// @x-scope "delete"
// @Param request_id path string true "Deletion request id"
// @Success 202 {object} dto.DeleteEventsResponse
// @Failure 400 {object} ierr.ErrorResponse "The request is completed or failed, or is a Phase 1 request"
// @Failure 403 {object} ierr.ErrorResponse "Caller lacks the capability, or is a service account"
// @Failure 404 {object} ierr.ErrorResponse "No deletion request with this id"
// @Failure 409 {object} ierr.ErrorResponse "The request has no recorded failure and is already queued for the next scheduled run"
// @Failure 500 {object} ierr.ErrorResponse "Server error"
// @Router /events/delete/{request_id}/retry [post]
func (h *EventsHandler) RetryEventDeletion(c *gin.Context) {
	response, err := h.eventDeletionService.Retry(c.Request.Context(), c.Param("request_id"))
	if err != nil {
		c.Error(err)
		return
	}

	c.JSON(http.StatusAccepted, response)
}
