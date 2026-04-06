package handlers

import (
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sheguard/backend/config"
	"github.com/sheguard/backend/services"
)

const (
	walkStatusPending   = "pending"
	walkStatusActive    = "active"
	walkStatusCompleted = "completed"
	walkStatusCancelled = "cancelled"

	walkCompletionManual      = "manual"
	walkCompletionAutoArrival = "auto_arrival"
)

type walkEventOptions struct {
	Status           string
	RequesterID      string
	RequesterName    string
	AccepterID       string
	AccepterName     string
	ActorID          string
	ActorName        string
	CompletionReason string
	DistanceMeters   *float64
	Extra            map[string]interface{}
}

type transitionDecision struct {
	AllowUpdate bool
	Idempotent  bool
	HTTPStatus  int
	ErrMessage  string
}

type walkHTTPError struct {
	Status  int
	Message string
}

func (e *walkHTTPError) Error() string {
	return e.Message
}

var walkTransitionLocks sync.Map

func withWalkLock(walkID string, fn func() error) error {
	if strings.TrimSpace(walkID) == "" {
		return fn()
	}
	lockValue, _ := walkTransitionLocks.LoadOrStore(walkID, &sync.Mutex{})
	lock := lockValue.(*sync.Mutex)

	lock.Lock()
	defer lock.Unlock()
	return fn()
}

func decideAcceptTransition(status, existingAccepterID, actingUserID string, invited bool) transitionDecision {
	status = strings.TrimSpace(status)
	existingAccepterID = strings.TrimSpace(existingAccepterID)
	actingUserID = strings.TrimSpace(actingUserID)

	if status == walkStatusActive && existingAccepterID == actingUserID {
		return transitionDecision{Idempotent: true}
	}
	if status != walkStatusPending {
		return transitionDecision{
			HTTPStatus: httpStatusConflict,
			ErrMessage: "walk can only be accepted while pending",
		}
	}
	if !invited {
		return transitionDecision{
			HTTPStatus: httpStatusForbidden,
			ErrMessage: "you are not invited to this walk",
		}
	}
	if existingAccepterID == actingUserID {
		return transitionDecision{Idempotent: true}
	}
	if existingAccepterID != "" && existingAccepterID != actingUserID {
		return transitionDecision{
			HTTPStatus: httpStatusConflict,
			ErrMessage: "walk has already been accepted",
		}
	}
	return transitionDecision{AllowUpdate: true}
}

func decideCompleteTransition(status string) transitionDecision {
	status = strings.TrimSpace(status)
	if status == walkStatusCompleted {
		return transitionDecision{Idempotent: true}
	}
	if status != walkStatusActive {
		return transitionDecision{
			HTTPStatus: httpStatusConflict,
			ErrMessage: "walk is not active",
		}
	}
	return transitionDecision{AllowUpdate: true}
}

func buildWalkEvent(eventType, walkID string, opts walkEventOptions) map[string]interface{} {
	occurredAt := time.Now().UTC().Format(time.RFC3339)
	payload := map[string]interface{}{
		"type":          strings.TrimSpace(eventType),
		"walkId":        strings.TrimSpace(walkID),
		"status":        strings.TrimSpace(opts.Status),
		"requesterId":   strings.TrimSpace(opts.RequesterID),
		"requesterName": strings.TrimSpace(opts.RequesterName),
		"accepterId":    strings.TrimSpace(opts.AccepterID),
		"accepterName":  strings.TrimSpace(opts.AccepterName),
		"actorId":       strings.TrimSpace(opts.ActorID),
		"actorName":     strings.TrimSpace(opts.ActorName),
		"occurredAt":    occurredAt,
		"timestamp":     occurredAt,
	}

	if strings.TrimSpace(opts.CompletionReason) != "" {
		payload["completionReason"] = strings.TrimSpace(opts.CompletionReason)
	}
	if opts.DistanceMeters != nil {
		payload["distanceMeters"] = *opts.DistanceMeters
	}
	for k, v := range opts.Extra {
		payload[k] = v
	}

	return payload
}

func toWalkPushData(event map[string]interface{}) services.FCMData {
	data := services.FCMData{}
	for key, value := range event {
		switch typed := value.(type) {
		case nil:
			data[key] = ""
		case string:
			data[key] = strings.TrimSpace(typed)
		case float64:
			data[key] = strconv.FormatFloat(typed, 'f', 2, 64)
		case float32:
			data[key] = strconv.FormatFloat(float64(typed), 'f', 2, 64)
		case bool:
			data[key] = strconv.FormatBool(typed)
		default:
			data[key] = strings.TrimSpace(fmt.Sprintf("%v", typed))
		}
	}
	return data
}

func notifyWalkEvent(targetUserID string, notification services.FCMNotification, event map[string]interface{}) {
	targetUserID = strings.TrimSpace(targetUserID)
	if targetUserID == "" {
		return
	}

	pushData := toWalkPushData(event)
	go func() {
		if err := services.SendPushToUser(targetUserID, notification, pushData); err != nil {
			log.Printf("Walk: failed to send push to %s: %v", targetUserID, err)
		}
	}()
	go func() {
		if err := BroadcastToUser(targetUserID, event); err != nil {
			log.Printf("Walk: failed to broadcast WS event to %s: %v", targetUserID, err)
		}
	}()
}

func resolveWalkNames(cfg *config.Config, requesterID, accepterID string) (string, string) {
	requesterName := "Someone"
	requesterID = strings.TrimSpace(requesterID)
	accepterID = strings.TrimSpace(accepterID)

	if requesterID != "" {
		if profile, _ := queryProfileByUserID(cfg, requesterID); profile != nil {
			if name, ok := profile["name"].(string); ok && strings.TrimSpace(name) != "" {
				requesterName = strings.TrimSpace(name)
			}
		}
	}

	accepterName := "Someone"
	if accepterID != "" {
		if profile, _ := queryProfileByUserID(cfg, accepterID); profile != nil {
			if name, ok := profile["name"].(string); ok && strings.TrimSpace(name) != "" {
				accepterName = strings.TrimSpace(name)
			}
		}
	}

	return requesterName, accepterName
}

const (
	httpStatusConflict  = 409
	httpStatusForbidden = 403
)
