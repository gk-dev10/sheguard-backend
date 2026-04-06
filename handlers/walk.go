package handlers

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/sheguard/backend/config"
	"github.com/sheguard/backend/services"
)

// InviteWalk creates a walk session and notifies the selected contacts.
func InviteWalk(c echo.Context) error {
	userID := c.Get("userId").(string)
	cfg := config.GetSupabaseConfig()

	var input struct {
		ContactIDs []string `json:"contactIds"`
	}
	if err := c.Bind(&input); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request body"})
	}
	if len(input.ContactIDs) == 0 {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "at least one contact is required"})
	}

	normalized := make([]string, 0, len(input.ContactIDs))
	seen := make(map[string]bool)
	for _, id := range input.ContactIDs {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		normalized = append(normalized, trimmed)
	}
	if len(normalized) == 0 {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "at least one valid contact is required"})
	}

	myContacts, _ := querySupabaseDocuments(cfg, "contacts", "ownerId", userID)
	allowed := make(map[string]bool)
	for _, contact := range myContacts {
		contactUserID, _ := contact["contactUserId"].(string)
		if contactUserID != "" {
			allowed[contactUserID] = true
		}
	}
	// Also check reverse direction (contacts who added me)
	reverseContacts, _ := querySupabaseDocuments(cfg, "contacts", "contactUserId", userID)
	for _, contact := range reverseContacts {
		ownerID, _ := contact["ownerId"].(string)
		if ownerID != "" {
			allowed[ownerID] = true
		}
	}
	for _, id := range normalized {
		if !allowed[id] {
			return c.JSON(http.StatusForbidden, map[string]string{"error": "you can only invite your own contacts"})
		}
	}

	existing, _ := querySupabaseDocuments(cfg, "walk_sessions", "requesterId", userID)
	for _, doc := range existing {
		status, _ := doc["status"].(string)
		if status == "pending" || status == "active" {
			return c.JSON(http.StatusConflict, map[string]string{"error": "you already have an active walk session"})
		}
	}

	// Also check if the user is an accepter in an active walk
	accepterDocs, _ := querySupabaseDocuments(cfg, "walk_sessions", "accepterId", userID)
	for _, doc := range accepterDocs {
		status, _ := doc["status"].(string)
		if status == "active" {
			return c.JSON(http.StatusConflict, map[string]string{"error": "you are already participating in an active walk"})
		}
	}

	requesterName, _ := resolveWalkNames(cfg, userID, "")

	walkData := map[string]interface{}{
		"requesterId": userID,
		"invitedIds":  normalized,
		"status":      "pending",
		"startedAt":   time.Now().UTC().Format(time.RFC3339),
	}

	walkDoc, err := createSupabaseDocument(cfg, "walk_sessions", walkData)
	if err != nil {
		log.Printf("Walk: create session failed for requester %s: %v", userID, err)
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to create walk session"})
	}

	walkID := valueAsString(walkDoc["$id"])

	inviteEvent := buildWalkEvent("walk_invite", walkID, walkEventOptions{
		Status:        walkStatusPending,
		RequesterID:   userID,
		RequesterName: requesterName,
		ActorID:       userID,
		ActorName:     requesterName,
	})

	notifiedCount := 0
	for _, contactUserID := range normalized {
		notifyWalkEvent(contactUserID, services.FCMNotification{
			Title: "Walk Invite",
			Body:  fmt.Sprintf("%s wants you to walk with them!", requesterName),
		}, inviteEvent)
		notifiedCount++
	}

	log.Printf("Walk: invite by %s (%s), invited %d contacts, walkId=%s", userID, requesterName, notifiedCount, walkID)

	return c.JSON(http.StatusOK, map[string]interface{}{
		"walkId":   walkID,
		"status":   "pending",
		"notified": notifiedCount,
	})
}

// AcceptWalk accepts a walk invitation and starts the walk session.
func AcceptWalk(c echo.Context) error {
	userID := c.Get("userId").(string)
	cfg := config.GetSupabaseConfig()
	walkID := c.Param("id")

	if walkID == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "walk ID is required"})
	}

	var (
		requesterID   string
		requesterName string
		accepterName  string
		updated       bool
	)

	err := withWalkLock(walkID, func() error {
		walkDoc, err := getSupabaseDocument(cfg, "walk_sessions", walkID)
		if err != nil {
			return &walkHTTPError{Status: http.StatusNotFound, Message: "walk session not found"}
		}

		status := valueAsString(walkDoc["status"])
		existingAccepterID := valueAsString(walkDoc["accepterId"])
		invitedIDs := extractStringArray(walkDoc, "invitedIds")
		invited := containsString(invitedIDs, userID)

		decision := decideAcceptTransition(status, existingAccepterID, userID, invited)
		if decision.Idempotent {
			requesterID = valueAsString(walkDoc["requesterId"])
			requesterName, accepterName = resolveWalkNames(cfg, requesterID, userID)
			return nil
		}
		if !decision.AllowUpdate {
			return &walkHTTPError{Status: decision.HTTPStatus, Message: decision.ErrMessage}
		}

		if _, err := updateSupabaseDocument(cfg, "walk_sessions", walkID, map[string]interface{}{
			"accepterId": userID,
			"status":     walkStatusActive,
		}); err != nil {
			return err
		}

		requesterID = valueAsString(walkDoc["requesterId"])
		requesterName, accepterName = resolveWalkNames(cfg, requesterID, userID)
		updated = true
		return nil
	})
	if err != nil {
		var httpErr *walkHTTPError
		if errors.As(err, &httpErr) {
			return c.JSON(httpErr.Status, map[string]string{"error": httpErr.Message})
		}
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to accept walk"})
	}

	if updated {
		event := buildWalkEvent("walk_accepted", walkID, walkEventOptions{
			Status:        walkStatusActive,
			RequesterID:   requesterID,
			RequesterName: requesterName,
			AccepterID:    userID,
			AccepterName:  accepterName,
			ActorID:       userID,
			ActorName:     accepterName,
			Extra: map[string]interface{}{
				"accepterId":   userID,
				"accepterName": accepterName,
			},
		})
		notifyWalkEvent(requesterID, services.FCMNotification{
			Title: "Walk Accepted",
			Body:  fmt.Sprintf("%s is now walking with you!", accepterName),
		}, event)
		log.Printf("Walk: accepted by %s (%s), walkId=%s", userID, accepterName, walkID)
	}

	return c.JSON(http.StatusOK, map[string]string{
		"message": "walk accepted",
		"walkId":  walkID,
	})
}

// RejectWalk rejects a walk invitation.
func RejectWalk(c echo.Context) error {
	userID := c.Get("userId").(string)
	cfg := config.GetSupabaseConfig()
	walkID := c.Param("id")

	if walkID == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "walk ID is required"})
	}

	walkDoc, err := getSupabaseDocument(cfg, "walk_sessions", walkID)
	if err != nil {
		return c.JSON(http.StatusNotFound, map[string]string{"error": "walk session not found"})
	}

	status, _ := walkDoc["status"].(string)
	if status != "pending" {
		return c.JSON(http.StatusConflict, map[string]string{"error": "walk can only be rejected while pending"})
	}

	invitedIDs := extractStringArray(walkDoc, "invitedIds")
	if !containsString(invitedIDs, userID) {
		return c.JSON(http.StatusForbidden, map[string]string{"error": "you are not invited to this walk"})
	}

	requesterID := valueAsString(walkDoc["requesterId"])

	rejectorProfile, _ := queryProfileByUserID(cfg, userID)
	rejectorName := "Someone"
	if rejectorProfile != nil {
		if name, ok := rejectorProfile["name"].(string); ok {
			rejectorName = name
		}
	}

	remainingIDs := make([]string, 0)
	for _, id := range invitedIDs {
		if id != userID {
			remainingIDs = append(remainingIDs, id)
		}
	}

	newStatus := "pending"
	if len(remainingIDs) == 0 {
		newStatus = "cancelled"
	}

	updateData := map[string]interface{}{
		"invitedIds": remainingIDs,
		"status":     newStatus,
	}
	if newStatus == walkStatusCancelled {
		updateData["endedAt"] = time.Now().UTC().Format(time.RFC3339)
	}

	_, err = updateSupabaseDocument(cfg, "walk_sessions", walkID, updateData)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to reject walk"})
	}

	requesterName, _ := resolveWalkNames(cfg, requesterID, "")
	event := buildWalkEvent("walk_rejected", walkID, walkEventOptions{
		Status:        newStatus,
		RequesterID:   requesterID,
		RequesterName: requesterName,
		ActorID:       userID,
		ActorName:     rejectorName,
		Extra: map[string]interface{}{
			"rejectorId":   userID,
			"rejectorName": rejectorName,
			"newStatus":    newStatus,
		},
	})
	notifyWalkEvent(requesterID, services.FCMNotification{
		Title: "Walk Invite Update",
		Body:  fmt.Sprintf("%s declined your walk invite.", rejectorName),
	}, event)

	log.Printf("Walk: rejected by %s (%s), walkId=%s, remaining=%d", userID, rejectorName, walkID, len(remainingIDs))

	return c.JSON(http.StatusOK, map[string]string{
		"message": "walk rejected",
		"walkId":  walkID,
	})
}

// CompleteWalk marks a walk session as completed.
func CompleteWalk(c echo.Context) error {
	userID := c.Get("userId").(string)
	cfg := config.GetSupabaseConfig()
	walkID := c.Param("id")

	if walkID == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "walk ID is required"})
	}

	var (
		requesterID   string
		accepterID    string
		requesterName string
		accepterName  string
		updated       bool
	)

	err := withWalkLock(walkID, func() error {
		walkDoc, err := getSupabaseDocument(cfg, "walk_sessions", walkID)
		if err != nil {
			return &walkHTTPError{Status: http.StatusNotFound, Message: "walk session not found"}
		}

		requesterID = valueAsString(walkDoc["requesterId"])
		accepterID = valueAsString(walkDoc["accepterId"])
		if userID != requesterID && userID != accepterID {
			return &walkHTTPError{Status: http.StatusForbidden, Message: "you are not part of this walk"}
		}

		status := valueAsString(walkDoc["status"])
		decision := decideCompleteTransition(status)
		if decision.Idempotent {
			requesterName, accepterName = resolveWalkNames(cfg, requesterID, accepterID)
			return nil
		}
		if !decision.AllowUpdate {
			return &walkHTTPError{Status: decision.HTTPStatus, Message: decision.ErrMessage}
		}

		if _, err := updateSupabaseDocument(cfg, "walk_sessions", walkID, map[string]interface{}{
			"status":  walkStatusCompleted,
			"endedAt": time.Now().UTC().Format(time.RFC3339),
		}); err != nil {
			return err
		}

		requesterName, accepterName = resolveWalkNames(cfg, requesterID, accepterID)
		updated = true
		return nil
	})
	if err != nil {
		var httpErr *walkHTTPError
		if errors.As(err, &httpErr) {
			return c.JSON(httpErr.Status, map[string]string{"error": httpErr.Message})
		}
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to complete walk"})
	}

	if updated {
		completerName := requesterName
		if userID == accepterID {
			completerName = accepterName
		}
		otherUserID := requesterID
		if userID == requesterID {
			otherUserID = accepterID
		}

		event := buildWalkEvent("walk_completed", walkID, walkEventOptions{
			Status:           walkStatusCompleted,
			RequesterID:      requesterID,
			RequesterName:    requesterName,
			AccepterID:       accepterID,
			AccepterName:     accepterName,
			ActorID:          userID,
			ActorName:        completerName,
			CompletionReason: walkCompletionManual,
			Extra: map[string]interface{}{
				"completedBy":   userID,
				"completerName": completerName,
			},
		})

		notifyWalkEvent(otherUserID, services.FCMNotification{
			Title: "Walk Completed",
			Body:  fmt.Sprintf("%s has arrived safely!", completerName),
		}, event)
		go func() {
			if err := BroadcastToUser(userID, event); err != nil {
				log.Printf("Walk: failed to broadcast completion event to completer %s: %v", userID, err)
			}
		}()
		log.Printf("Walk: completed by %s, walkId=%s", userID, walkID)
	}

	return c.JSON(http.StatusOK, map[string]string{
		"message": "walk completed",
		"walkId":  walkID,
	})
}

// CancelWalk cancels a pending or active walk session.
func CancelWalk(c echo.Context) error {
	userID := c.Get("userId").(string)
	cfg := config.GetSupabaseConfig()
	walkID := c.Param("id")

	if walkID == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "walk ID is required"})
	}

	walkDoc, err := getSupabaseDocument(cfg, "walk_sessions", walkID)
	if err != nil {
		return c.JSON(http.StatusNotFound, map[string]string{"error": "walk session not found"})
	}

	requesterID := valueAsString(walkDoc["requesterId"])
	accepterID := valueAsString(walkDoc["accepterId"])
	status := valueAsString(walkDoc["status"])
	if status != walkStatusPending && status != walkStatusActive {
		return c.JSON(http.StatusConflict, map[string]string{"error": "walk cannot be cancelled in current state"})
	}
	if userID != requesterID && userID != accepterID {
		return c.JSON(http.StatusForbidden, map[string]string{"error": "you are not allowed to cancel this walk"})
	}

	_, err = updateSupabaseDocument(cfg, "walk_sessions", walkID, map[string]interface{}{
		"status":  walkStatusCancelled,
		"endedAt": time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to cancel walk"})
	}

	cancellerProfile, _ := queryProfileByUserID(cfg, userID)
	cancellerName := "Someone"
	if cancellerProfile != nil {
		if name, ok := cancellerProfile["name"].(string); ok {
			cancellerName = name
		}
	}

	otherUserID := requesterID
	if userID == requesterID {
		otherUserID = accepterID
	}

	requesterName, accepterName := resolveWalkNames(cfg, requesterID, accepterID)
	event := buildWalkEvent("walk_cancelled", walkID, walkEventOptions{
		Status:        walkStatusCancelled,
		RequesterID:   requesterID,
		RequesterName: requesterName,
		AccepterID:    accepterID,
		AccepterName:  accepterName,
		ActorID:       userID,
		ActorName:     cancellerName,
		Extra: map[string]interface{}{
			"cancelledBy":   userID,
			"cancellerName": cancellerName,
		},
	})

	recipients := make(map[string]bool)
	if strings.TrimSpace(otherUserID) != "" {
		recipients[otherUserID] = true
	}
	invitedIDs := extractStringArray(walkDoc, "invitedIds")
	for _, invitedID := range invitedIDs {
		if strings.TrimSpace(invitedID) != "" && invitedID != userID {
			recipients[invitedID] = true
		}
	}
	for recipientID := range recipients {
		notifyWalkEvent(recipientID, services.FCMNotification{
			Title: "Walk Cancelled",
			Body:  fmt.Sprintf("%s cancelled the walk session.", cancellerName),
		}, event)
	}

	log.Printf("Walk: cancelled by %s, walkId=%s", userID, walkID)

	return c.JSON(http.StatusOK, map[string]string{
		"message": "walk cancelled",
		"walkId":  walkID,
	})
}

// GetActiveWalk returns the user's current active or pending walk session.
func GetActiveWalk(c echo.Context) error {
	userID := c.Get("userId").(string)
	cfg := config.GetSupabaseConfig()

	docs, _ := querySupabaseDocuments(cfg, "walk_sessions", "requesterId", userID)
	if doc := pickLatestWalkByStatus(docs, "active", "pending"); doc != nil {
		doc["role"] = "requester"
		doc["active"] = true
		if walkID := valueAsString(doc["$id"]); walkID != "" {
			doc["walkId"] = walkID
		}
		requesterName, accepterName := resolveWalkNames(cfg, userID, valueAsString(doc["accepterId"]))
		doc["requesterName"] = requesterName
		if valueAsString(doc["accepterId"]) != "" {
			doc["accepterName"] = accepterName
		}
		return c.JSON(http.StatusOK, doc)
	}

	docs, _ = querySupabaseDocuments(cfg, "walk_sessions", "accepterId", userID)
	if doc := pickLatestWalkByStatus(docs, "active"); doc != nil {
		doc["role"] = "accepter"
		doc["active"] = true
		if walkID := valueAsString(doc["$id"]); walkID != "" {
			doc["walkId"] = walkID
		}
		requesterName, accepterName := resolveWalkNames(cfg, valueAsString(doc["requesterId"]), userID)
		doc["requesterName"] = requesterName
		doc["accepterName"] = accepterName
		return c.JSON(http.StatusOK, doc)
	}

	inviteDocs, _ := queryPendingWalkInvitesForUser(cfg, userID)
	if invite := pickLatestInvite(inviteDocs); invite != nil {
		invite["role"] = "invitee"
		invite["active"] = true
		if walkID := valueAsString(invite["$id"]); walkID != "" {
			invite["walkId"] = walkID
		}
		requesterID := valueAsString(invite["requesterId"])
		if requesterID != "" {
			requesterName, _ := resolveWalkNames(cfg, requesterID, "")
			invite["requesterName"] = requesterName
		}
		return c.JSON(http.StatusOK, invite)
	}

	return c.JSON(http.StatusOK, map[string]interface{}{
		"active": false,
	})
}

func queryPendingWalkInvitesForUser(cfg *config.Config, userID string) ([]map[string]interface{}, error) {
	params := url.Values{}
	params.Set("status", "eq.pending")
	params.Set("invited_ids", fmt.Sprintf("cs.{%s}", userID))
	params.Set("select", "*")
	params.Set("limit", "50")

	resp, err := doSupabaseServiceRequest(cfg, http.MethodGet, "walk_sessions", params, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("Supabase error (%d) while fetching pending invites", resp.StatusCode)
	}

	rows, err := decodeRows(resp)
	if err != nil {
		return nil, err
	}

	result := make([]map[string]interface{}, 0, len(rows))
	for _, row := range rows {
		result = append(result, toAppData("walk_sessions", row))
	}
	return result, nil
}

func pickLatestWalkByStatus(docs []map[string]interface{}, statuses ...string) map[string]interface{} {
	if len(docs) == 0 || len(statuses) == 0 {
		return nil
	}

	for _, desiredStatus := range statuses {
		var best map[string]interface{}
		var bestTime time.Time
		for _, doc := range docs {
			status := valueAsString(doc["status"])
			if status != desiredStatus {
				continue
			}
			startedAt := parseRFC3339(valueAsString(doc["startedAt"]))
			if best == nil || startedAt.After(bestTime) {
				best = doc
				bestTime = startedAt
			}
		}
		if best != nil {
			return best
		}
	}
	return nil
}

func pickLatestInvite(docs []map[string]interface{}) map[string]interface{} {
	var best map[string]interface{}
	var bestTime time.Time

	for _, doc := range docs {
		if valueAsString(doc["status"]) != "pending" {
			continue
		}
		if strings.TrimSpace(valueAsString(doc["accepterId"])) != "" {
			continue
		}
		startedAt := parseRFC3339(valueAsString(doc["startedAt"]))
		if best == nil || startedAt.After(bestTime) {
			best = doc
			bestTime = startedAt
		}
	}
	return best
}

func parseRFC3339(value string) time.Time {
	if strings.TrimSpace(value) == "" {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}
	}
	return parsed
}

func valueAsString(value interface{}) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(v)
	case fmt.Stringer:
		return strings.TrimSpace(v.String())
	case float64:
		if v == float64(int64(v)) {
			return fmt.Sprintf("%d", int64(v))
		}
		return strings.TrimSpace(fmt.Sprintf("%v", v))
	case float32:
		if v == float32(int64(v)) {
			return fmt.Sprintf("%d", int64(v))
		}
		return strings.TrimSpace(fmt.Sprintf("%v", v))
	case int:
		return fmt.Sprintf("%d", v)
	case int64:
		return fmt.Sprintf("%d", v)
	case int32:
		return fmt.Sprintf("%d", v)
	case int16:
		return fmt.Sprintf("%d", v)
	case int8:
		return fmt.Sprintf("%d", v)
	case uint:
		return fmt.Sprintf("%d", v)
	case uint64:
		return fmt.Sprintf("%d", v)
	case uint32:
		return fmt.Sprintf("%d", v)
	case uint16:
		return fmt.Sprintf("%d", v)
	case uint8:
		return fmt.Sprintf("%d", v)
	default:
		return strings.TrimSpace(fmt.Sprintf("%v", v))
	}
}

func extractStringArray(doc map[string]interface{}, key string) []string {
	result := make([]string, 0)
	if arr, ok := doc[key].([]interface{}); ok {
		for _, v := range arr {
			if s, ok := v.(string); ok {
				result = append(result, s)
			}
		}
	}
	return result
}

func containsString(arr []string, target string) bool {
	for _, item := range arr {
		if item == target {
			return true
		}
	}
	return false
}
