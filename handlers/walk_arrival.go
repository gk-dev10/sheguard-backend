package handlers

import (
	"log"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/sheguard/backend/config"
	"github.com/sheguard/backend/services"
)

const walkArrivalThresholdMeters = 50.0

func maybeAutoCompleteWalkForAccepter(cfg *config.Config, accepterID string, accepterLat, accepterLng float64) {
	accepterID = strings.TrimSpace(accepterID)
	if cfg == nil || accepterID == "" {
		return
	}

	docs, err := querySupabaseDocuments(cfg, "walk_sessions", "accepterId", accepterID)
	if err != nil {
		return
	}
	activeWalk := pickLatestWalkByStatus(docs, walkStatusActive)
	if activeWalk == nil {
		return
	}

	walkID := valueAsString(activeWalk["$id"])
	requesterID := valueAsString(activeWalk["requesterId"])
	if walkID == "" || requesterID == "" {
		return
	}

	requesterLoc, err := querySupabaseDocumentByField(cfg, "user_locations", "userId", requesterID)
	if err != nil || requesterLoc == nil {
		return
	}

	requesterLat, okLat := valueAsFloat64(requesterLoc["lat"])
	requesterLng, okLng := valueAsFloat64(requesterLoc["lng"])
	if !okLat || !okLng {
		return
	}

	distanceMeters := haversineDistanceMeters(accepterLat, accepterLng, requesterLat, requesterLng)
	if distanceMeters > walkArrivalThresholdMeters {
		return
	}

	if err := autoCompleteWalkByArrival(cfg, walkID, requesterID, accepterID, distanceMeters); err != nil {
		log.Printf("Walk auto-arrival failed for walk %s: %v", walkID, err)
	}
}

func autoCompleteWalkByArrival(cfg *config.Config, walkID, requesterID, accepterID string, distanceMeters float64) error {
	return withWalkLock(walkID, func() error {
		walkDoc, err := getSupabaseDocument(cfg, "walk_sessions", walkID)
		if err != nil {
			return nil
		}

		status := valueAsString(walkDoc["status"])
		decision := decideCompleteTransition(status)
		if decision.Idempotent {
			return nil
		}
		if !decision.AllowUpdate {
			return nil
		}

		if _, err := updateSupabaseDocument(cfg, "walk_sessions", walkID, map[string]interface{}{
			"status":  walkStatusCompleted,
			"endedAt": time.Now().UTC().Format(time.RFC3339),
		}); err != nil {
			return err
		}

		requesterName, accepterName := resolveWalkNames(cfg, requesterID, accepterID)
		event := buildWalkEvent("walk_completed", walkID, walkEventOptions{
			Status:           walkStatusCompleted,
			RequesterID:      requesterID,
			RequesterName:    requesterName,
			AccepterID:       accepterID,
			AccepterName:     accepterName,
			ActorID:          accepterID,
			ActorName:        accepterName,
			CompletionReason: walkCompletionAutoArrival,
			DistanceMeters:   &distanceMeters,
			Extra: map[string]interface{}{
				"completedBy":   accepterID,
				"completerName": accepterName,
			},
		})

		notifyWalkEvent(requesterID, services.FCMNotification{
			Title: "Walk Completed",
			Body:  accepterName + " reached your location.",
		}, event)

		go func() {
			if err := BroadcastToUser(accepterID, event); err != nil {
				log.Printf("Walk: failed to broadcast auto-arrival event to %s: %v", accepterID, err)
			}
		}()

		return nil
	})
}

func haversineDistanceMeters(lat1, lng1, lat2, lng2 float64) float64 {
	const earthRadiusMeters = 6371000.0
	toRadians := func(deg float64) float64 { return deg * math.Pi / 180.0 }

	dLat := toRadians(lat2 - lat1)
	dLng := toRadians(lng2 - lng1)
	rLat1 := toRadians(lat1)
	rLat2 := toRadians(lat2)

	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(rLat1)*math.Cos(rLat2)*math.Sin(dLng/2)*math.Sin(dLng/2)
	c := 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
	return earthRadiusMeters * c
}

func valueAsFloat64(value interface{}) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(typed), 64)
		if err != nil {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}
