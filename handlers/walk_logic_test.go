package handlers

import "testing"

func TestHaversineDistanceMeters(t *testing.T) {
	same := haversineDistanceMeters(12.9716, 77.5946, 12.9716, 77.5946)
	if same > 0.01 {
		t.Fatalf("expected near-zero distance, got %.6f", same)
	}

	// Roughly 111 meters north for ~0.001 degree latitude.
	distance := haversineDistanceMeters(12.9716, 77.5946, 12.9726, 77.5946)
	if distance < 100 || distance > 130 {
		t.Fatalf("expected ~111m distance, got %.2f", distance)
	}
}

func TestDecideAcceptTransition(t *testing.T) {
	cases := []struct {
		name         string
		status       string
		existing     string
		acting       string
		invited      bool
		allowUpdate  bool
		idempotent   bool
		expectedCode int
	}{
		{
			name:        "pending invited first accept",
			status:      walkStatusPending,
			existing:    "",
			acting:      "u2",
			invited:     true,
			allowUpdate: true,
		},
		{
			name:       "active same accepter idempotent",
			status:     walkStatusActive,
			existing:   "u2",
			acting:     "u2",
			invited:    true,
			idempotent: true,
		},
		{
			name:         "pending not invited forbidden",
			status:       walkStatusPending,
			existing:     "",
			acting:       "u3",
			invited:      false,
			expectedCode: httpStatusForbidden,
		},
		{
			name:         "completed cannot accept",
			status:       walkStatusCompleted,
			existing:     "u2",
			acting:       "u2",
			invited:      true,
			expectedCode: httpStatusConflict,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			decision := decideAcceptTransition(tc.status, tc.existing, tc.acting, tc.invited)
			if decision.AllowUpdate != tc.allowUpdate {
				t.Fatalf("allowUpdate mismatch: expected %v got %v", tc.allowUpdate, decision.AllowUpdate)
			}
			if decision.Idempotent != tc.idempotent {
				t.Fatalf("idempotent mismatch: expected %v got %v", tc.idempotent, decision.Idempotent)
			}
			if tc.expectedCode != 0 && decision.HTTPStatus != tc.expectedCode {
				t.Fatalf("status code mismatch: expected %d got %d", tc.expectedCode, decision.HTTPStatus)
			}
		})
	}
}

func TestDecideCompleteTransition(t *testing.T) {
	active := decideCompleteTransition(walkStatusActive)
	if !active.AllowUpdate || active.Idempotent {
		t.Fatalf("active walk should allow completion update")
	}

	completed := decideCompleteTransition(walkStatusCompleted)
	if !completed.Idempotent || completed.AllowUpdate {
		t.Fatalf("completed walk should be idempotent")
	}

	pending := decideCompleteTransition(walkStatusPending)
	if pending.HTTPStatus != httpStatusConflict {
		t.Fatalf("pending walk should return conflict, got %d", pending.HTTPStatus)
	}
}
