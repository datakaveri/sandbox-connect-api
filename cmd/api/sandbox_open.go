package main

import (
	"fmt"
	"net/http"
	"regexp"
	"sandbox-backend-service/pkg/utils"
	"time"
)

// Open in Sandbox states returned by POST /v1/sandbox/open.
const (
	sandboxOpenLive         = "live"
	sandboxOpenStarting     = "starting"
	sandboxOpenScheduled    = "scheduled"
	sandboxOpenNeedsBooking = "needs_booking"
)

const maxDatabankIDLength = 128

var databankIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// validateDatabankID checks the dataset ID sent by the UI. Access to the
// databank itself is enforced by Files Connect with the user's own token.
func validateDatabankID(id string) error {
	if id == "" || len(id) > maxDatabankIDLength || !databankIDPattern.MatchString(id) {
		return fmt.Errorf("databankId must be 1-%d characters of letters, digits, '-' or '_'", maxDatabankIDLength)
	}
	return nil
}

type SandboxOpenRequest struct {
	DatabankID string `json:"databankId" validate:"required"`
}

type SandboxOpenResponse struct {
	State        string `json:"state" enums:"live,starting,scheduled,needs_booking"`
	BookingID    int64  `json:"bookingId,omitempty"`
	NotebookName string `json:"notebookName,omitempty"`
	NotebookURL  string `json:"notebookUrl,omitempty"`
	SlotStart    string `json:"slotStart,omitempty"`
	SlotEnd      string `json:"slotEnd,omitempty"`
}

// sandboxOpenBooking is one of the user's current bookings, with the linked
// notebook's image when the slot lifecycle has created the notebook.
type sandboxOpenBooking struct {
	ID           int64
	Status       string
	NotebookName string
	SlotStart    time.Time
	SlotEnd      time.Time
	ImageName    *string
}

// istWallClock reads a slot time as IST. slot_start and slot_end are stored
// without a time zone as IST wall-clock times, and pgx returns them as UTC.
func istWallClock(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), istLocation())
}

// sandboxOpenStatusRank orders booking statuses by preference: a running
// notebook first, then one starting, then the next scheduled slot.
var sandboxOpenStatusRank = map[string]int{
	"active":        0,
	"shutting_down": 0,
	"ready":         1,
	"scheduled":     2,
}

// pickSandboxOpenBooking returns the booking Open in Sandbox should use, or
// nil when the user has none. Within a rank the earliest slot wins.
func pickSandboxOpenBooking(bookings []sandboxOpenBooking) *sandboxOpenBooking {
	var best *sandboxOpenBooking
	for i := range bookings {
		b := &bookings[i]
		rank, ok := sandboxOpenStatusRank[b.Status]
		if !ok {
			continue
		}
		if best == nil {
			best = b
			continue
		}
		bestRank := sandboxOpenStatusRank[best.Status]
		if rank < bestRank || (rank == bestRank && b.SlotStart.Before(best.SlotStart)) {
			best = b
		}
	}
	return best
}

// buildSandboxOpenResponse maps the chosen booking to the response contract.
// notebookURL builds the URL for a notebook name and image.
func buildSandboxOpenResponse(b *sandboxOpenBooking, notebookURL func(name string, image *string) string) SandboxOpenResponse {
	if b == nil {
		return SandboxOpenResponse{State: sandboxOpenNeedsBooking}
	}
	resp := SandboxOpenResponse{
		BookingID:    b.ID,
		NotebookName: b.NotebookName,
		SlotEnd:      b.SlotEnd.Format(time.RFC3339),
	}
	switch b.Status {
	case "active", "shutting_down":
		resp.State = sandboxOpenLive
		resp.NotebookURL = notebookURL(b.NotebookName, b.ImageName)
	case "ready":
		resp.State = sandboxOpenStarting
		resp.NotebookURL = notebookURL(b.NotebookName, b.ImageName)
	default:
		resp.State = sandboxOpenScheduled
		resp.SlotStart = b.SlotStart.Format(time.RFC3339)
	}
	return resp
}

// openSandbox godoc
// @Summary      Open a dataset in the sandbox
// @Description  Used by the UI's "Open in Sandbox" action in booking mode. Returns the user's current sandbox instead of creating a new one.
// @Description
// @Description  `state` is `live` when a booking is `active` or `shutting_down` (open `notebookUrl`), `starting` when it is `ready` (poll `GET /v1/notebook/status/{notebookName}`, then open `notebookUrl`), `scheduled` when only a future booking exists (`slotStart` says when it opens), and `needs_booking` when the user has none (send them to the booking screen and pass `databankId` to `POST /v1/bookings`).
// @Description
// @Description  An existing sandbox is returned whatever dataset it was booked for; its `DATABANK_ID` is not changed. Only registered when API_BOOKINGS_ENABLED=true.
// @Tags         bookings
// @Accept       json
// @Produce      json
// @Param        request  body  SandboxOpenRequest  true  "Dataset to open"
// @Success      200  {object}  SandboxOpenResponse
// @Failure      401  {object}  Error401
// @Failure      403  {object}  Error403
// @Failure      422  {object}  Error422
// @Failure      429  {object}  Error429
// @Failure      500  {object}  Error500
// @Security     BearerAuth
// @Router       /v1/sandbox/open [post]
func (app *application) openSandbox(w http.ResponseWriter, r *http.Request) {
	logger := getLogger(r)
	userInfo, ok := r.Context().Value(UserContextKey).(UserInfo)
	if !ok {
		sendResponse(w, logger, http.StatusUnauthorized, "Unauthorized")
		return
	}

	req, err := utils.DecodeAndValidate[SandboxOpenRequest](r.Body, logger)
	if err != nil {
		sendError(w, logger, http.StatusUnprocessableEntity, "Invalid body")
		return
	}
	if err := validateDatabankID(req.DatabankID); err != nil {
		sendError(w, logger, http.StatusUnprocessableEntity, err.Error())
		return
	}

	query := `
		SELECT b.id, b.status, b.notebook_name, b.slot_start, b.slot_end, n.image_name
		FROM bookings b
		LEFT JOIN LATERAL (
			SELECT image_name
			FROM notebooks
			WHERE events[array_upper(events, 1)] <> 'deleted'
			  AND (id = b.notebook_id OR booking_id = b.id)
			ORDER BY id DESC
			LIMIT 1
		) n ON true
		WHERE b.user_id = $1
		  AND b.status = ANY($2::varchar[])
	`
	rows, err := app.pgPool.Pool.Query(r.Context(), query, userInfo.Sub, activeBookingStatuses)
	if err != nil {
		logger.Error("failed to look up bookings for sandbox open", "error", err)
		sendError(w, logger, http.StatusInternalServerError, "Internal server error")
		return
	}
	defer rows.Close()

	var bookings []sandboxOpenBooking
	for rows.Next() {
		var b sandboxOpenBooking
		if err := rows.Scan(&b.ID, &b.Status, &b.NotebookName, &b.SlotStart, &b.SlotEnd, &b.ImageName); err != nil {
			logger.Error("failed to scan booking for sandbox open", "error", err)
			sendError(w, logger, http.StatusInternalServerError, "Internal server error")
			return
		}
		b.SlotStart, b.SlotEnd = istWallClock(b.SlotStart), istWallClock(b.SlotEnd)
		bookings = append(bookings, b)
	}
	if err := rows.Err(); err != nil {
		logger.Error("failed to read bookings for sandbox open", "error", err)
		sendError(w, logger, http.StatusInternalServerError, "Internal server error")
		return
	}

	namespace := userInfo.Sub
	cfg := app.env.NotebookConfig
	resp := buildSandboxOpenResponse(pickSandboxOpenBooking(bookings), func(name string, image *string) string {
		return generateNotebookURL(cfg.KubeFlowURL, namespace, name, image, cfg.DisableInit, cfg.StartupNotebookFilename)
	})
	logger.Info("sandbox open resolved", "state", resp.State, "booking_id", resp.BookingID, "databank_id", req.DatabankID)
	sendResponseJson(w, logger, http.StatusOK, resp)
}
