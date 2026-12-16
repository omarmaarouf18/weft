package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	storage "github.com/omarmaarouf18/weft/ports/saas-auth/internal/docstorage"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/models"
	"github.com/omarmaarouf18/weft/ports/saas-auth/internal/storetest"
)

func TestUpdateProfile_SelfServiceAndSecurity(t *testing.T) {
	s := storetest.Open(t)
	ctx := context.Background()
	defer func() {
		_ = s.DropDatabase(context.Background())
	}()

	mockStorage, _ := storage.NewLocalStorage(t.TempDir(), "/api/v1", testDocSecret, "", "test")
	mockDispatcher := &mockOTPDispatcher{}

	a := legacyNewAuth(t, s, mockDispatcher, mockStorage)

	userA := &models.User{
		ID:        "usr-profile-a",
		Email:     "userA@example.com",
		Username:  "user_a_orig",
		Role:      models.RoleUser,
		IsActive:  true,
		KYCStatus: models.KYCNone,
		CreatedAt: time.Now(),
	}
	if err := s.CreateUser(ctx, userA); err != nil {
		t.Fatalf("failed to seed userA: %v", err)
	}

	userB := &models.User{
		ID:        "usr-profile-b",
		Email:     "userB@example.com",
		Username:  "user_b_orig",
		Role:      models.RoleUser,
		IsActive:  true,
		KYCStatus: models.KYCNone,
		CreatedAt: time.Now(),
	}
	if err := s.CreateUser(ctx, userB); err != nil {
		t.Fatalf("failed to seed userB: %v", err)
	}

	tokenA, err := testToken(userA.ID, string(userA.Role), userA.ID, userA.Email)
	if err != nil {
		t.Fatalf("failed to generate tokenA: %v", err)
	}

	tokenB, err := testToken(userB.ID, string(userB.Role), userB.ID, userB.Email)
	if err != nil {
		t.Fatalf("failed to generate tokenB: %v", err)
	}

	// 1. Successful Profile Update (username, phone, frequent_addresses)
	t.Run("Successful Profile Update", func(t *testing.T) {
		reqPayload := map[string]any{
			"username": "user_a_updated",
			"phone":    "+201012345678",
			"frequent_addresses": []string{
				"123 Nile St, Cairo",
				"456 Pyramids Rd, Giza",
			},
		}
		bodyBytes, _ := json.Marshal(reqPayload)
		req := httptest.NewRequest(http.MethodPatch, "/auth/user", bytes.NewReader(bodyBytes))
		req.Header.Set("Authorization", "Bearer "+tokenA)
		rec := httptest.NewRecorder()

		a.UpdateProfile(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("Expected 200 OK for profile update, got %d. Body: %s", rec.Code, rec.Body.String())
		}

		// Verify database state directly
		fetched := s.GetByID(ctx, userA.ID)
		if fetched == nil {
			t.Fatalf("User A missing from database after update")
		}
		if fetched.Username != "user_a_updated" {
			t.Errorf("Expected updated username 'user_a_updated', got '%s'", fetched.Username)
		}
		if fetched.Phone != "+201012345678" {
			t.Errorf("Expected updated phone '+201012345678', got '%s'", fetched.Phone)
		}
		if len(fetched.FrequentAddresses) != 2 || fetched.FrequentAddresses[0] != "123 Nile St, Cairo" {
			t.Errorf("Expected frequent_addresses ['123 Nile St, Cairo', '456 Pyramids Rd, Giza'], got %v", fetched.FrequentAddresses)
		}

		// Also verify GET /auth/user returns the new fields
		reqGet := httptest.NewRequest(http.MethodGet, "/auth/user?user_token="+tokenA, nil)
		recGet := httptest.NewRecorder()
		a.GetUser(recGet, reqGet)
		if recGet.Code != http.StatusOK {
			t.Fatalf("Expected 200 OK for GET /auth/user, got %d. Body: %s", recGet.Code, recGet.Body.String())
		}
		var getResp map[string]any
		_ = json.Unmarshal(recGet.Body.Bytes(), &getResp)
		if getResp["phone"] != "+201012345678" {
			t.Errorf("Expected GET /auth/user to include phone '+201012345678', got %v", getResp["phone"])
		}
	})

	// 2. IDOR Protection Test: Attempting to update User B's profile using User A's token MUST fail with 403
	t.Run("IDOR Protection: Mismatched User ID in Body Fails with 403", func(t *testing.T) {
		reqPayload := map[string]any{
			"user_id":  userB.ID, // Mismatched target user
			"username": "hacked_user_b",
		}
		bodyBytes, _ := json.Marshal(reqPayload)
		req := httptest.NewRequest(http.MethodPatch, "/auth/user", bytes.NewReader(bodyBytes))
		req.Header.Set("Authorization", "Bearer "+tokenA) // User A token
		rec := httptest.NewRecorder()

		a.UpdateProfile(rec, req)

		if rec.Code != http.StatusForbidden {
			t.Fatalf("IDOR SECURITY DEFECT: Expected 403 Forbidden when User A attempts to update User B via user_id in body, got %d. Body: %s", rec.Code, rec.Body.String())
		}

		// Confirm User B's profile was NOT modified
		fetchedB := s.GetByID(ctx, userB.ID)
		if fetchedB.Username == "hacked_user_b" {
			t.Fatalf("IDOR CRITICAL VULNERABILITY: User B's username was mutated by User A!")
		}

		// Test mismatched user_token in body
		reqPayload2 := map[string]any{
			"user_token": tokenB, // User B token in body while header is User A
			"username":   "hacked_user_b_v2",
		}
		bodyBytes2, _ := json.Marshal(reqPayload2)
		req2 := httptest.NewRequest(http.MethodPatch, "/auth/user", bytes.NewReader(bodyBytes2))
		req2.Header.Set("Authorization", "Bearer "+tokenA)
		rec2 := httptest.NewRecorder()

		a.UpdateProfile(rec2, req2)

		if rec2.Code != http.StatusForbidden {
			t.Fatalf("IDOR SECURITY DEFECT: Expected 403 Forbidden when passing mismatched user_token in body, got %d", rec2.Code)
		}
	})

	// 3. Sensitive Field Smuggling: Attempting to update email/password/role/kyc_status MUST be ignored
	t.Run("Sensitive Field Smuggling Attempts Ignored", func(t *testing.T) {
		reqPayload := map[string]any{
			"email":      "hacked_email@example.com",
			"password":   "hacked_password123",
			"role":       "owner",
			"kyc_status": "approved",
			"is_active":  false,
			"username":   "user_a_legit_update",
		}
		bodyBytes, _ := json.Marshal(reqPayload)
		req := httptest.NewRequest(http.MethodPatch, "/auth/user", bytes.NewReader(bodyBytes))
		req.Header.Set("Authorization", "Bearer "+tokenA)
		rec := httptest.NewRecorder()

		a.UpdateProfile(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("Expected 200 OK for partial profile update with ignored sensitive fields, got %d. Body: %s", rec.Code, rec.Body.String())
		}

		// Verify that sensitive fields were NOT changed
		fetched := s.GetByID(ctx, userA.ID)
		if fetched.Email != "userA@example.com" {
			t.Errorf("SECURITY DEFECT: User email was mutated via PATCH payload! Expected userA@example.com, got %s", fetched.Email)
		}
		if fetched.Role != models.RoleUser {
			t.Errorf("SECURITY DEFECT: User role was escalated via PATCH payload! Expected user, got %s", fetched.Role)
		}
		if fetched.KYCStatus != models.KYCNone {
			t.Errorf("SECURITY DEFECT: User kyc_status was escalated via PATCH payload! Got %s", fetched.KYCStatus)
		}
		if !fetched.IsActive {
			t.Errorf("SECURITY DEFECT: User is_active was mutated via PATCH payload!")
		}
		if fetched.Username != "user_a_legit_update" {
			t.Errorf("Expected legitimate username update to 'user_a_legit_update', got '%s'", fetched.Username)
		}
	})

	// 4. Frequent Addresses Length Validation (> 10 entries fails with 400)
	t.Run("Frequent Addresses Exceeding 10 Entries Fails", func(t *testing.T) {
		tooManyAddresses := make([]string, 11)
		for i := 0; i < 11; i++ {
			tooManyAddresses[i] = fmt.Sprintf("Address #%d", i+1)
		}

		reqPayload := map[string]any{
			"frequent_addresses": tooManyAddresses,
		}
		bodyBytes, _ := json.Marshal(reqPayload)
		req := httptest.NewRequest(http.MethodPatch, "/auth/user", bytes.NewReader(bodyBytes))
		req.Header.Set("Authorization", "Bearer "+tokenA)
		rec := httptest.NewRecorder()

		a.UpdateProfile(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("Expected 400 Bad Request when frequent_addresses exceeds 10 entries, got %d. Body: %s", rec.Code, rec.Body.String())
		}
	})

	// 5. Request Body Exceeding 1MB Limit Rejected
	t.Run("Request Body Exceeding 1MB Limit Rejected", func(t *testing.T) {
		largePadding := make([]byte, (1<<20)+100)
		for i := range largePadding {
			largePadding[i] = 'a'
		}

		reqPayload := map[string]any{
			"username": "user_a_overflow",
			"padding":  string(largePadding),
		}
		bodyBytes, _ := json.Marshal(reqPayload)
		req := httptest.NewRequest(http.MethodPatch, "/auth/user", bytes.NewReader(bodyBytes))
		req.Header.Set("Authorization", "Bearer "+tokenA)
		rec := httptest.NewRecorder()

		a.UpdateProfile(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("Expected 400 Bad Request when request body exceeds 1MB cap, got %d. Body: %s", rec.Code, rec.Body.String())
		}
	})

	// 6. Invalid Phone Format Rejected with 400
	t.Run("Invalid Phone Format Rejected with 400", func(t *testing.T) {
		reqPayload := map[string]any{
			"phone": "invalid-phone-123",
		}
		bodyBytes, _ := json.Marshal(reqPayload)
		req := httptest.NewRequest(http.MethodPatch, "/auth/user", bytes.NewReader(bodyBytes))
		req.Header.Set("Authorization", "Bearer "+tokenA)
		rec := httptest.NewRecorder()

		a.UpdateProfile(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("Expected 400 Bad Request for malformed phone, got %d. Body: %s", rec.Code, rec.Body.String())
		}
		if !bytes.Contains(rec.Body.Bytes(), []byte("invalid phone number format")) {
			t.Errorf("Expected 'invalid phone number format' error, got %s", rec.Body.String())
		}
	})

	// 7. Empty Phone String Rejected with 400
	t.Run("Empty Phone String Rejected with 400", func(t *testing.T) {
		reqPayload := map[string]any{
			"phone": "   ",
		}
		bodyBytes, _ := json.Marshal(reqPayload)
		req := httptest.NewRequest(http.MethodPatch, "/auth/user", bytes.NewReader(bodyBytes))
		req.Header.Set("Authorization", "Bearer "+tokenA)
		rec := httptest.NewRecorder()

		a.UpdateProfile(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("Expected 400 Bad Request for empty phone, got %d. Body: %s", rec.Code, rec.Body.String())
		}
		if !bytes.Contains(rec.Body.Bytes(), []byte("phone number cannot be empty")) {
			t.Errorf("Expected 'phone number cannot be empty' error, got %s", rec.Body.String())
		}
	})

	// 8. Duplicate Username Conflict Returns Clean 409 Without Raw Driver Text
	t.Run("Duplicate Username Conflict Returns Clean 409 Without Raw Driver Text", func(t *testing.T) {
		reqPayload := map[string]any{
			"username": userB.Username, // user_b_orig
		}
		bodyBytes, _ := json.Marshal(reqPayload)
		req := httptest.NewRequest(http.MethodPatch, "/auth/user", bytes.NewReader(bodyBytes))
		req.Header.Set("Authorization", "Bearer "+tokenA)
		rec := httptest.NewRecorder()

		a.UpdateProfile(rec, req)

		if rec.Code != http.StatusConflict {
			t.Fatalf("Expected 409 Conflict for duplicate username, got %d. Body: %s", rec.Code, rec.Body.String())
		}
		if bytes.Contains(rec.Body.Bytes(), []byte("E11000")) || bytes.Contains(rec.Body.Bytes(), []byte("duplicate key")) {
			t.Errorf("SECURITY DEFECT: Raw Mongo driver error string leaked in response body! Got: %s", rec.Body.String())
		}
		if !bytes.Contains(rec.Body.Bytes(), []byte("username is already taken")) {
			t.Errorf("Expected 'username is already taken' error message, got %s", rec.Body.String())
		}
	})
}
