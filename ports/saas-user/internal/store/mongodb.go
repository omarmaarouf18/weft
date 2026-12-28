// Package store provides the MongoDB-backed persistent data store for the user-service.
package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/omarmaarouf18/weft/ports/saas-user/internal/logsafe"
	"math"
	"regexp"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/omarmaarouf18/weft/ports/saas-user/internal/models"
)

// MongoDB is a persistent store for services, jobs, wallets, and the transaction ledger.
type MongoDB struct {
	client            *mongo.Client
	db                *mongo.Database
	services          *mongo.Collection
	jobs              *mongo.Collection
	wallets           *mongo.Collection
	ledger            *mongo.Collection
	platConfig        *mongo.Collection
	subscriptions     *mongo.Collection
	ratings           *mongo.Collection
	payoutRequests    *mongo.Collection
	employeeLocations *mongo.Collection

	seedDemo bool

	releaseEscrowBeforePlatformWalletHook func(ctx context.Context) error
}

// NewMongoDB prepares the collections of db, ensures every index and seeds
// the platform configuration (and, with seedDemo, the demo services). The
// connection belongs to the caller (the kit's MongoDB driver).
func NewMongoDB(ctx context.Context, db *mongo.Database, seedDemo bool) (*MongoDB, error) {
	s := &MongoDB{
		client:            db.Client(),
		db:                db,
		seedDemo:          seedDemo,
		services:          db.Collection("services"),
		jobs:              db.Collection("jobs"),
		wallets:           db.Collection("wallets"),
		ledger:            db.Collection("transaction_ledger"),
		platConfig:        db.Collection("platform_config"),
		subscriptions:     db.Collection("subscriptions"),
		ratings:           db.Collection("ratings"),
		payoutRequests:    db.Collection("payout_requests"),
		employeeLocations: db.Collection("employee_locations"),
	}
	if err := s.ensureIndexes(ctx); err != nil {
		return nil, err
	}
	if err := s.ensureAdminAuditIndexes(ctx); err != nil {
		return nil, err
	}
	// BE-ERR: seeding failures fail startup in every environment. A missing
	// platform config or central wallet otherwise surfaces much later as
	// money-path errors, and a half-seeded demo dataset as flaky behaviour.
	if err := s.ensurePlatformConfig(ctx); err != nil {
		return nil, err
	}
	if err := s.ensureSeedData(ctx); err != nil {
		return nil, err
	}
	logsafe.Printf("[USER-STORE] Ready on MongoDB database %s", db.Name())
	return s, nil
}

func (s *MongoDB) DropDatabase(ctx context.Context) error {
	return s.db.Drop(ctx)
}

func (s *MongoDB) ensureIndexes(ctx context.Context) error {
	// 2dsphere spatial index on services.location
	if _, err := s.services.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "location", Value: "2dsphere"}},
	}); err != nil {
		return fmt.Errorf("services 2dsphere index: %w", err)
	}
	if _, err := s.services.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "tenant_id", Value: 1}},
	}); err != nil {
		return fmt.Errorf("services tenant_id index: %w", err)
	}
	if _, err := s.jobs.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "owner_id", Value: 1}},
	}); err != nil {
		return fmt.Errorf("jobs owner_id index: %w", err)
	}
	if _, err := s.jobs.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "user_id", Value: 1}},
	}); err != nil {
		return fmt.Errorf("jobs user_id index: %w", err)
	}
	if _, err := s.jobs.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "employee_id", Value: 1}},
	}); err != nil {
		return fmt.Errorf("jobs employee_id index: %w", err)
	}
	if _, err := s.jobs.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "service_id", Value: 1}},
	}); err != nil {
		return fmt.Errorf("jobs service_id index: %w", err)
	}
	if _, err := s.jobs.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "owner_id", Value: 1}, {Key: "status", Value: 1}},
	}); err != nil {
		return fmt.Errorf("jobs owner_id_status index: %w", err)
	}
	if _, err := s.jobs.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "current_offered_employee_id", Value: 1}},
	}); err != nil {
		return fmt.Errorf("jobs current_offered_employee_id index: %w", err)
	}
	if _, err := s.jobs.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "status", Value: 1}, {Key: "offer_expires_at", Value: 1}},
	}); err != nil {
		return fmt.Errorf("jobs status_offer_expires_at index: %w", err)
	}
	// ADR-0028 §4.2 v2 list-query indexes: customer + owner dashboards page
	// by status ordered newest-first; the courier board filters active
	// states by (status, sub_status).
	if _, err := s.jobs.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "user_id", Value: 1}, {Key: "status", Value: 1}, {Key: "created_at", Value: -1}},
	}); err != nil {
		return fmt.Errorf("jobs user_id_status_created_at index: %w", err)
	}
	if _, err := s.jobs.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "employee_id", Value: 1}, {Key: "status", Value: 1}, {Key: "sub_status", Value: 1}},
	}); err != nil {
		return fmt.Errorf("jobs employee_id_status_sub_status index: %w", err)
	}
	if _, err := s.jobs.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "owner_id", Value: 1}, {Key: "status", Value: 1}, {Key: "created_at", Value: -1}},
	}); err != nil {
		return fmt.Errorf("jobs owner_id_status_created_at index: %w", err)
	}
	if _, err := s.wallets.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "tenant_id", Value: 1}}, Options: options.Index().SetUnique(true),
	}); err != nil {
		return fmt.Errorf("wallets tenant_id index: %w", err)
	}
	if _, err := s.ledger.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "tenant_id", Value: 1}, {Key: "timestamp", Value: -1}},
	}); err != nil {
		return fmt.Errorf("ledger composite index: %w", err)
	}
	if _, err := s.subscriptions.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "tenant_id", Value: 1}}, Options: options.Index().SetUnique(true),
	}); err != nil {
		return fmt.Errorf("subscriptions tenant_id index: %w", err)
	}
	if _, err := s.ratings.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "rated_user", Value: 1}},
	}); err != nil {
		return fmt.Errorf("ratings rated_user index: %w", err)
	}
	if _, err := s.ratings.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "job_id", Value: 1}, {Key: "rated_by", Value: 1}},
		Options: options.Index().SetUnique(true),
	}); err != nil {
		return fmt.Errorf("ratings compound unique index: %w", err)
	}
	if _, err := s.payoutRequests.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "tenant_id", Value: 1}, {Key: "created_at", Value: -1}},
	}); err != nil {
		return fmt.Errorf("payoutRequests composite index: %w", err)
	}
	if _, err := s.employeeLocations.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "tenant_id", Value: 1},
			{Key: "employee_id", Value: 1},
		},
		Options: options.Index().SetUnique(true),
	}); err != nil {
		return fmt.Errorf("employeeLocations unique index: %w", err)
	}
	if _, err := s.employeeLocations.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "updated_at", Value: 1}},
	}); err != nil {
		return fmt.Errorf("employeeLocations updated_at index: %w", err)
	}
	logsafe.Printf("[USER-STORE] All indexes ensured")
	return nil
}

// ensurePlatformConfig seeds the global platform config (0% fee — SaaS
// subscription revenue model per ADR-0017) and the platform central wallet.
// A duplicate key means another instance seeded it concurrently and is not
// an error; any other failure is returned (BE-ERR).
func (s *MongoDB) ensurePlatformConfig(ctx context.Context) error {
	var cfg models.PlatformConfig
	err := s.platConfig.FindOne(ctx, bson.M{"_id": "global"}).Decode(&cfg)
	if err == nil {
		return nil
	}
	if !errors.Is(err, mongo.ErrNoDocuments) {
		return fmt.Errorf("store: read platform config: %w", err)
	}
	if _, err := s.platConfig.InsertOne(ctx, models.PlatformConfig{
		ID: "global", PlatformFeePercentage: 0.0, PlatformWalletID: "platform-central",
	}); err != nil && !mongo.IsDuplicateKeyError(err) {
		return fmt.Errorf("store: seed platform config: %w", err)
	}
	if _, err := s.wallets.InsertOne(ctx, models.Wallet{
		ID: "platform-central", TenantID: "platform", UpdatedAt: time.Now().UTC(),
	}); err != nil && !mongo.IsDuplicateKeyError(err) {
		return fmt.Errorf("store: seed platform wallet: %w", err)
	}
	logsafe.Printf("[USER-STORE] Platform config seeded (0% fee)")
	return nil
}

// ensureSeedData inserts demo services and courier locations when
// SEED_DEMO_DATA=true. Any failure is returned (BE-ERR).
func (s *MongoDB) ensureSeedData(ctx context.Context) error {
	if !s.seedDemo {
		return nil
	}
	count, err := s.services.CountDocuments(ctx, bson.M{})
	if err != nil {
		return fmt.Errorf("store: seed count services: %w", err)
	}
	if count == 0 {
		seeds := seedServices()
		docs := make([]interface{}, len(seeds))
		for i := range seeds {
			docs[i] = seeds[i]
		}
		if _, err := s.services.InsertMany(ctx, docs); err != nil {
			return fmt.Errorf("store: seed services: %w", err)
		}
		logsafe.Printf("[USER-STORE] Seeded %d services", len(seeds))
	}

	// Seed initial active courier locations for seeded and mock tenants
	now := time.Now().UTC()
	seedCouriers := []struct {
		tenantID   string
		employeeID string
		lat, lon   float64
	}{
		{"seed", "emp-seed", 30.0444, 31.2357},
		{"kyc-approved-owner", "active-employee-under-kyc-approved-owner", 30.0444, 31.2357},
		{"kyc-approved-owner", "active-employee", 30.0444, 31.2357},
		{"kyc-approved-owner", "emp-1", 30.0444, 31.2357},
		{"kyc-approved-owner-pricing", "emp-under-kyc-approved-owner-pricing", 30.0, 30.0},
		{"owner-tenant-100", "emp-under-owner-tenant-100", 30.0444, 31.2357},
		{"leak-owner", "emp-under-leak-owner", 30.0444, 31.2357},
		{"rec-owner-1", "emp-under-rec-owner-1", 30.0, 30.0},
		{"idem-owner-1", "emp-under-idem-owner-1", 30.0, 30.0},
	}
	for _, sc := range seedCouriers {
		if err := s.UpsertEmployeeLocation(ctx, &models.EmployeeLocation{
			TenantID:   sc.tenantID,
			EmployeeID: sc.employeeID,
			Latitude:   sc.lat,
			Longitude:  sc.lon,
			UpdatedAt:  now,
		}); err != nil {
			return fmt.Errorf("store: seed courier location %s/%s: %w", sc.tenantID, sc.employeeID, err)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Service operations — with 2dsphere spatial queries
// ---------------------------------------------------------------------------

var (
	ErrServiceExists   = errors.New("store: service already exists")
	ErrServiceNotFound = errors.New("store: service not found")
)

// CreateService inserts a new service. A duplicate ID returns
// ErrServiceExists; any other insert failure is returned wrapped (BE-ERR).
func (s *MongoDB) CreateService(ctx context.Context, svc *models.Service) error {
	svc.Location = models.NewGeoJSONPoint(svc.Latitude, svc.Longitude)
	if _, err := s.services.InsertOne(ctx, svc); err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return ErrServiceExists
		}
		return fmt.Errorf("store: create service: %w", err)
	}
	return nil
}

// UpdateService updates an existing service record in MongoDB.
func (s *MongoDB) UpdateService(ctx context.Context, svc *models.Service) error {
	svc.Location = models.NewGeoJSONPoint(svc.Latitude, svc.Longitude)
	filter := bson.M{"_id": svc.ID, "tenant_id": svc.TenantID}
	update := bson.M{"$set": svc}
	res, err := s.services.UpdateOne(ctx, filter, update)
	if err != nil {
		logsafe.Printf("[USER-STORE] UpdateService error: %v", err)
		return err
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("service not found or tenant mismatch")
	}
	return nil
}

// UpdateServiceFields updates specific fields of an existing service record in MongoDB,
// preventing concurrent field-level clobbers (Q10).
func (s *MongoDB) UpdateServiceFields(ctx context.Context, id, tenantID string, fields bson.M) (*models.Service, error) {
	if len(fields) == 0 {
		return s.GetServiceByID(ctx, id), nil
	}
	fields["updated_at"] = time.Now().UTC()
	filter := bson.M{"_id": id, "tenant_id": tenantID}
	update := bson.M{"$set": fields}
	opts := options.FindOneAndUpdate().SetReturnDocument(options.After)
	res := s.services.FindOneAndUpdate(ctx, filter, update, opts)
	if res.Err() != nil {
		if res.Err() == mongo.ErrNoDocuments {
			return nil, fmt.Errorf("service not found or tenant mismatch")
		}
		logsafe.Printf("[USER-STORE] UpdateServiceFields error: %v", res.Err())
		return nil, res.Err()
	}
	var updated models.Service
	if err := res.Decode(&updated); err != nil {
		return nil, fmt.Errorf("failed to decode updated service: %w", err)
	}
	return &updated, nil
}

// AdminListServices returns a paginated list of services matching filters for the reviewer console.
func (s *MongoDB) AdminListServices(ctx context.Context, tenantID, name string, hasPhoto, hidden *bool, page, limit int64) ([]models.Service, int64, error) {
	if page < 1 {
		page = 1
	}
	if limit < 1 || limit > 100 {
		limit = 20
	}
	skip := (page - 1) * limit

	filter := bson.M{}
	if tenantID != "" {
		filter["tenant_id"] = tenantID
	}
	if name != "" {
		filter["name"] = bson.M{"$regex": regexp.QuoteMeta(name), "$options": "i"}
	}
	if hasPhoto != nil {
		if *hasPhoto {
			filter["photo_url"] = bson.M{"$exists": true, "$nin": bson.A{"", nil}}
		} else {
			filter["$or"] = bson.A{
				bson.M{"photo_url": bson.M{"$exists": false}},
				bson.M{"photo_url": ""},
				bson.M{"photo_url": nil},
			}
		}
	}
	if hidden != nil {
		if *hidden {
			filter["is_hidden"] = true
		} else {
			filter["$or"] = bson.A{
				bson.M{"is_hidden": bson.M{"$exists": false}},
				bson.M{"is_hidden": false},
			}
		}
	}

	total, err := s.services.CountDocuments(ctx, filter)
	if err != nil {
		return nil, 0, fmt.Errorf("store: count services: %w", err)
	}

	opts := options.Find().SetSort(bson.D{{Key: "_id", Value: -1}}).SetSkip(skip).SetLimit(limit)
	cur, err := s.services.Find(ctx, filter, opts)
	if err != nil {
		return nil, 0, fmt.Errorf("store: find services: %w", err)
	}
	defer cur.Close(ctx)

	var svcs []models.Service
	if err := cur.All(ctx, &svcs); err != nil {
		return nil, 0, fmt.Errorf("store: decode services: %w", err)
	}
	if svcs == nil {
		svcs = []models.Service{}
	}
	return svcs, total, nil
}

// AdminSetServiceHidden updates the visibility of a service (hide or unhide).
func (s *MongoDB) AdminSetServiceHidden(ctx context.Context, serviceID string, isHidden bool, reviewerID, reason string) (*models.Service, error) {
	now := time.Now().UTC()
	var update bson.M
	if isHidden {
		update = bson.M{
			"$set": bson.M{
				"is_hidden":     true,
				"hidden_reason": reason,
				"hidden_by":     reviewerID,
				"updated_at":    now,
			},
		}
	} else {
		update = bson.M{
			"$set": bson.M{
				"is_hidden":     false,
				"hidden_reason": "",
				"hidden_by":     "",
				"updated_at":    now,
			},
		}
	}

	opts := options.FindOneAndUpdate().SetReturnDocument(options.After)
	res := s.services.FindOneAndUpdate(ctx, bson.M{"_id": serviceID}, update, opts)
	if res.Err() != nil {
		if errors.Is(res.Err(), mongo.ErrNoDocuments) {
			return nil, ErrServiceNotFound
		}
		return nil, fmt.Errorf("store: update service visibility: %w", res.Err())
	}
	var svc models.Service
	if err := res.Decode(&svc); err != nil {
		return nil, fmt.Errorf("store: decode updated service: %w", err)
	}
	return &svc, nil
}

// AdminRemoveServicePhoto removes the photo from a service in MongoDB and returns the previous service object.
func (s *MongoDB) AdminRemoveServicePhoto(ctx context.Context, serviceID string) (*models.Service, error) {
	var oldSvc models.Service
	if err := s.services.FindOne(ctx, bson.M{"_id": serviceID}).Decode(&oldSvc); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, ErrServiceNotFound
		}
		return nil, fmt.Errorf("store: find service %s: %w", serviceID, err)
	}

	if oldSvc.PhotoURL == "" {
		return nil, fmt.Errorf("service has no photo to remove")
	}

	now := time.Now().UTC()
	_, err := s.services.UpdateOne(ctx, bson.M{"_id": serviceID}, bson.M{
		"$set": bson.M{
			"photo_url":  "",
			"updated_at": now,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("store: remove service photo: %w", err)
	}
	return &oldSvc, nil
}

// ListServices uses MongoDB $nearSphere for proximity filtering instead of linear Haversine scan.
func (s *MongoDB) ListServices(ctx context.Context, sortBy string, nearBy bool, refLat, refLon, maxDistKm float64, limit, offset int64) []models.ServiceWithPrice {
	limit, offset = clampPage(limit, offset, 50, 200)
	var filter bson.M
	notHidden := bson.A{
		bson.M{"is_hidden": bson.M{"$exists": false}},
		bson.M{"is_hidden": false},
	}
	if nearBy {
		if maxDistKm <= 0 {
			maxDistKm = 50
		}
		filter = bson.M{
			"location": bson.M{
				"$nearSphere": bson.M{
					"$geometry":    bson.M{"type": "Point", "coordinates": bson.A{refLon, refLat}},
					"$maxDistance": maxDistKm * 1000, // meters
				},
			},
			"$or":          notHidden,
			"owner_closed": bson.M{"$ne": true},
		}
	} else {
		filter = bson.M{
			"$or":          notHidden,
			"owner_closed": bson.M{"$ne": true},
		}
	}

	opts := options.Find().SetLimit(limit).SetSkip(offset)
	cursor, err := s.services.Find(ctx, filter, opts)
	if err != nil {
		logsafe.Printf("[USER-STORE] ListServices error: %v", err)
		return nil
	}
	defer cursor.Close(ctx)

	var svcs []models.Service
	if err := cursor.All(ctx, &svcs); err != nil {
		logsafe.Printf("[USER-STORE] ListServices decode: %v", err)
		return nil
	}

	var result []models.ServiceWithPrice
	for _, svc := range svcs {
		dist := haversineKm(refLat, refLon, svc.Latitude, svc.Longitude)
		finalPrice := svc.TenantBasePrice + (dist * svc.TenantPricePerKM)
		finalPrice = math.Round(finalPrice*100) / 100
		dist = math.Round(dist*100) / 100
		// ADR-0025: attach hours evaluation per item (pure CPU, no extra I/O);
		// nothing is filtered here — hours-closed services stay listed.
		isOpen, reopens := models.EvaluateServiceSchedule(svc, time.Now().UTC())
		result = append(result, models.ServiceWithPrice{
			Service: svc, DistanceKM: dist, FinalPrice: finalPrice,
			IsOpenNow: isOpen, ReopensAt: reopens,
		})
	}

	if sortBy == "price" {
		// Sort by FinalPrice ascending.
		for i := 0; i < len(result)-1; i++ {
			for j := i + 1; j < len(result); j++ {
				if result[j].FinalPrice < result[i].FinalPrice {
					result[i], result[j] = result[j], result[i]
				}
			}
		}
	}
	return result
}

// ListServicesOpenOnly returns ListServices results excluding services whose
// tenant is closed (missing/unpaid/expired subscription per ADR-0024).
// It reuses the ListServices geo query unchanged rather than adding a second
// query path; closed-ness is evaluated per distinct tenant via the shared
// models.Subscription.IsClosed predicate. NOTE: filtering is post-query, so a
// page may come back short (count < limit) when closed tenants occupy slots —
// accepted per ADR-0024 (closed tenants are expected to be rare; pushing the
// tenant set into the Mongo filter would cost an unbounded subscriptions scan
// per listing request). The unfiltered ListServices remains for owner/debug use.
func (s *MongoDB) ListServicesOpenOnly(ctx context.Context, sortBy string, nearBy bool, refLat, refLon, maxDistKm float64, limit, offset int64) []models.ServiceWithPrice {
	all := s.ListServices(ctx, sortBy, nearBy, refLat, refLon, maxDistKm, limit, offset)
	if len(all) == 0 {
		return all
	}
	now := time.Now().UTC()
	closed := make(map[string]bool, len(all))
	open := make([]models.ServiceWithPrice, 0, len(all))
	for _, svc := range all {
		isClosed, seen := closed[svc.TenantID]
		if !seen {
			isClosed = s.GetSubscription(ctx, svc.TenantID).IsClosed(now)
			closed[svc.TenantID] = isClosed
		}
		if !isClosed {
			open = append(open, svc)
		}
	}
	return open
}

// ---------------------------------------------------------------------------
// Job operations
// ---------------------------------------------------------------------------

func (s *MongoDB) CreateJob(ctx context.Context, job *models.Job) error {
	_, err := s.jobs.InsertOne(ctx, job)
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return fmt.Errorf("job %q already exists", job.ID)
		}
		return fmt.Errorf("store: create job: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// ADR-0028 status_history plumbing
// ---------------------------------------------------------------------------

// historyPushDoc flattens one status_history entry into its BSON shape
// (empty optional fields omitted, mirroring the model's json omitempty).
func historyPushDoc(e models.JobStatusHistoryEntry) bson.M {
	doc := bson.M{"status": e.Status, "at": e.At, "actor_role": e.ActorRole}
	if e.SubStatus != "" {
		doc["sub_status"] = e.SubStatus
	}
	if e.ActorID != "" {
		doc["actor_id"] = e.ActorID
	}
	if e.Reason != "" {
		doc["reason"] = e.Reason
	}
	return doc
}

// withHistory merges an optional ADR-0028 status_history $push into an
// operator update so the entry is appended atomically inside the very same
// CAS update as the transition. push == nil (no entry supplied) changes
// nothing — existing callers keep their exact behavior.
func withHistory(update, push bson.M) bson.M {
	if push == nil {
		return update
	}
	for k, v := range push {
		update[k] = v
	}
	return update
}

// historyPush builds the $push fragment for caller-provided entries.
// The zero entry is rejected here (Status must be known): operator updates
// cannot reference fields, so dynamic "$status" entries are only legal in
// the dedicated pipeline updates (SubmitCancellationRequest and
// CASCancellationRequestStatus).
func historyPush(hist ...models.JobStatusHistoryEntry) bson.M {
	if len(hist) == 0 || hist[0].Status == "" {
		return nil
	}
	return bson.M{"$push": bson.M{"status_history": historyPushDoc(hist[0])}}
}

func (s *MongoDB) GetJob(ctx context.Context, id string) *models.Job {
	var job models.Job
	if err := s.jobs.FindOne(ctx, bson.M{"_id": id}).Decode(&job); err != nil {
		return nil
	}
	return &job
}

func (s *MongoDB) GetJobsByEmployee(ctx context.Context, employeeID string) ([]*models.Job, error) {
	var jobs []*models.Job
	filter := bson.M{
		"$or": []bson.M{
			{"employee_id": employeeID},
			{
				"current_offered_employee_id": employeeID,
				"status":                      models.JobStatusPendingDispatch,
			},
		},
	}
	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}).SetLimit(100)
	cursor, err := s.jobs.Find(ctx, filter, opts)
	if err != nil {
		return nil, fmt.Errorf("store: get jobs by employee: %w", err)
	}
	defer cursor.Close(ctx)
	if err := cursor.All(ctx, &jobs); err != nil {
		return nil, fmt.Errorf("store: decode jobs by employee: %w", err)
	}
	if jobs == nil {
		jobs = make([]*models.Job, 0)
	}
	return jobs, nil
}

func (s *MongoDB) GetJobsByOwner(ctx context.Context, ownerID string) ([]*models.Job, error) {
	if s == nil || s.jobs == nil {
		return []*models.Job{}, nil
	}
	var jobs []*models.Job
	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}).SetLimit(100)
	cursor, err := s.jobs.Find(ctx, bson.M{"owner_id": ownerID}, opts)
	if err != nil {
		return nil, fmt.Errorf("store: get jobs by owner: %w", err)
	}
	defer cursor.Close(ctx)
	if err := cursor.All(ctx, &jobs); err != nil {
		return nil, fmt.Errorf("store: decode jobs by owner: %w", err)
	}
	if jobs == nil {
		jobs = make([]*models.Job, 0)
	}
	return jobs, nil
}

func (s *MongoDB) GetJobsByCustomer(ctx context.Context, customerID string) ([]*models.Job, error) {
	if s == nil || s.jobs == nil {
		return []*models.Job{}, nil
	}
	var jobs []*models.Job
	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}).SetLimit(100)
	cursor, err := s.jobs.Find(ctx, bson.M{"user_id": customerID}, opts)
	if err != nil {
		return nil, fmt.Errorf("store: get jobs by customer: %w", err)
	}
	defer cursor.Close(ctx)
	if err := cursor.All(ctx, &jobs); err != nil {
		return nil, fmt.Errorf("store: decode jobs by customer: %w", err)
	}
	if jobs == nil {
		jobs = make([]*models.Job, 0)
	}
	return jobs, nil
}

func (s *MongoDB) UpdateJobStatus(ctx context.Context, id string, status models.JobStatus, hist ...models.JobStatusHistoryEntry) error {
	filter := bson.M{"_id": id}
	switch status {
	case models.JobStatusCompleted:
		filter["status"] = bson.M{"$in": []models.JobStatus{
			models.JobStatusActive,
			models.JobStatusCompleted,
		}}
	case models.JobStatusActive:
		filter["status"] = bson.M{"$in": []models.JobStatus{
			models.JobStatusPending,
			models.JobStatusPendingDispatch,
			models.JobStatusAwaitingPriceResponse,
		}}
	case models.JobStatusCancelled:
		filter["status"] = bson.M{"$nin": []models.JobStatus{
			models.JobStatusCompleted,
			models.JobStatusCancelled,
		}}
	default:
		filter["status"] = bson.M{"$nin": []models.JobStatus{
			models.JobStatusCompleted,
			models.JobStatusCancelled,
		}}
	}

	res, err := s.jobs.UpdateOne(ctx, filter, withHistory(
		bson.M{"$set": v2StatusSetDoc(status, hist)},
		historyPush(hist...)))
	if err != nil {
		return fmt.Errorf("store: update job: %w", err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("job_state_changed: job %q not found or invalid status transition to %s", id, status)
	}
	return nil
}

// v2StatusSetDoc implements the ADR-0028 §2.9 sub_status column rule for
// $set-based status writes: sub_status exists ONLY while the job status is
// active — leaving active clears it. Entering active carries the
// accepted-entry sub_status (heading_to_pickup) when the provided history
// entries declare one; an entry-less active transition leaves the column
// untouched.
func v2StatusSetDoc(status models.JobStatus, hist []models.JobStatusHistoryEntry) bson.M {
	set := bson.M{"status": status, "updated_at": time.Now().UTC()}
	if status != models.JobStatusActive {
		set["sub_status"] = ""
		return set
	}
	for _, e := range hist {
		if e.SubStatus != "" {
			set["sub_status"] = e.SubStatus
			break
		}
	}
	return set
}

func (s *MongoDB) UpdateJobLockedEscrow(ctx context.Context, id string, amount float64) error {
	if err := checkAmount(amount); err != nil {
		return err
	}
	res, err := s.jobs.UpdateOne(ctx, bson.M{"_id": id},
		bson.M{"$set": bson.M{"locked_escrow_amount": amount, "updated_at": time.Now().UTC()}})
	if err != nil {
		return fmt.Errorf("store: update job locked escrow: %w", err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("job %q not found", id)
	}
	return nil
}

func (s *MongoDB) UpdateJobReconciliation(ctx context.Context, id string, status models.JobStatus, note string, failureReason string, lockedEscrow float64, hist ...models.JobStatusHistoryEntry) error {
	filter := bson.M{"_id": id}
	switch status {
	case models.JobStatusCompleted:
		filter["status"] = bson.M{"$in": []models.JobStatus{
			models.JobStatusEscrowReconciliationRequired,
			models.JobStatusCompleted,
		}}
	case models.JobStatusCancelled:
		filter["status"] = bson.M{"$in": []models.JobStatus{
			models.JobStatusEscrowReconciliationRequired,
			models.JobStatusCancelled,
		}}
	case models.JobStatusEscrowReconciliationRequired:
		filter["status"] = bson.M{"$ne": models.JobStatusCompleted}
	default:
		filter["status"] = bson.M{"$nin": []models.JobStatus{
			models.JobStatusCompleted,
			models.JobStatusCancelled,
		}}
	}

	res, err := s.jobs.UpdateOne(ctx, filter, withHistory(
		bson.M{"$set": bson.M{
			"status":                status,
			"sub_status":            "",
			"reconciliation_note":   note,
			"escrow_failure_reason": failureReason,
			"locked_escrow_amount":  lockedEscrow,
			"updated_at":            time.Now().UTC(),
		}},
		historyPush(hist...)))
	if err != nil {
		return fmt.Errorf("store: update job reconciliation: %w", err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("job_state_changed: job %q not found or invalid status transition to %s", id, status)
	}
	return nil
}

func (s *MongoDB) UpdateJobPriceProposal(ctx context.Context, id string, proposedPrice *float64, proposedBy string, expiresAt *time.Time, hist ...models.JobStatusHistoryEntry) error {
	var priceMatch any = nil
	if proposedPrice != nil {
		priceMatch = bson.M{"$in": []any{nil, *proposedPrice}}
	}
	filter := bson.M{
		"_id":            id,
		"status":         models.JobStatusAwaitingPriceResponse,
		"proposed_price": priceMatch,
	}
	res, err := s.jobs.UpdateOne(ctx, filter, withHistory(
		bson.M{"$set": bson.M{
			"proposed_price":            proposedPrice,
			"proposed_by":               proposedBy,
			"price_proposal_expires_at": expiresAt,
			"updated_at":                time.Now().UTC(),
		}},
		historyPush(hist...)))
	if err != nil {
		return fmt.Errorf("store: update job price proposal: %w", err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("job_state_changed: job %q not in status awaiting_price_response or price proposal already exists", id)
	}
	return nil
}

// SubmitCancellationRequest records an employee's cancellation request with
// CAS: exactly one live ("pending") request may exist. The filter pins both
// the assignable statuses and the not-pending precondition, so concurrent
// double-submits collapse to a single winner.
//
// The optional status_history entry (ADR-0028 §2.3) is appended in the same
// update. An entry with empty Status records a status-UNCHANGED request
// event: the update becomes a pipeline so "status" can reference the
// document's live "$status" instead of a stale pre-read.
func (s *MongoDB) SubmitCancellationRequest(ctx context.Context, id, reason string, requestedAt time.Time, hist ...models.JobStatusHistoryEntry) error {
	filter := bson.M{
		"_id":    id,
		"status": bson.M{"$in": []models.JobStatus{models.JobStatusActive, models.JobStatusAwaitingPriceResponse}},
		"$or": []bson.M{
			{"cancellation_request_status": bson.M{"$exists": false}},
			{"cancellation_request_status": bson.M{"$ne": "pending"}},
		},
	}
	set := bson.M{
		"cancellation_request_reason": reason,
		"cancellation_requested_at":   requestedAt,
		"cancellation_request_status": "pending",
		"updated_at":                  time.Now().UTC(),
	}
	var update any
	if push := historyPushPipeline(hist...); push != nil {
		update = []bson.M{{"$set": set}, push}
	} else {
		update = bson.M{"$set": set}
	}
	res, err := s.jobs.UpdateOne(ctx, filter, update)
	if err != nil {
		return fmt.Errorf("store: submit cancellation request: %w", err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("cancellation_request_state_changed: job %q not in an assignable status or a cancellation request is already pending", id)
	}
	return nil
}

// historyPushPipeline builds a status-UNION-agnostic history APPEND as a
// pipeline $set stage for event entries. An entry with empty Status
// references the document's live "$status" (pipeline updates only). $push
// is an update operator, NOT a pipeline stage — inside an update pipeline
// an array appends via $set + $concatArrays over the null-safe current
// array. Returns nil when no entry is provided.
func historyPushPipeline(hist ...models.JobStatusHistoryEntry) bson.M {
	if len(hist) == 0 {
		return nil
	}
	e := hist[0]
	status := any(e.Status)
	if e.Status == "" {
		status = "$status"
	}
	doc := bson.M{"status": status, "at": e.At, "actor_role": e.ActorRole}
	if e.SubStatus != "" {
		doc["sub_status"] = e.SubStatus
	}
	if e.ActorID != "" {
		doc["actor_id"] = e.ActorID
	}
	if e.Reason != "" {
		doc["reason"] = e.Reason
	}
	return bson.M{"$set": bson.M{"status_history": bson.M{"$concatArrays": bson.A{
		bson.M{"$ifNull": bson.A{"$status_history", bson.A{}}},
		bson.A{doc},
	}}}}
}

// CASCancellationRequestStatus flips a pending request to a terminal state
// ("approved", "rejected") or to "expired". The filter carries the expected
// pre-state so a late owner response landing after lazy expiry (or a racing
// second response) misses instead of re-applying — the UpdateJobPriceProposal
// job_state_changed pattern.
//
// Like SubmitCancellationRequest, an entry with empty Status appends a
// status-unchanged request event referencing the live "$status" in a
// pipeline update.
func (s *MongoDB) CASCancellationRequestStatus(ctx context.Context, id, newStatus string, hist ...models.JobStatusHistoryEntry) error {
	set := bson.M{
		"cancellation_request_status": newStatus,
		"updated_at":                  time.Now().UTC(),
	}
	var update any
	if push := historyPushPipeline(hist...); push != nil {
		update = []bson.M{{"$set": set}, push}
	} else {
		update = bson.M{"$set": set}
	}
	res, err := s.jobs.UpdateOne(ctx,
		bson.M{
			"_id":                         id,
			"cancellation_request_status": "pending",
		},
		update)
	if err != nil {
		return fmt.Errorf("store: resolve cancellation request: %w", err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("cancellation_request_state_changed: job %q has no pending cancellation request", id)
	}
	return nil
}

// ReopenCancellationRequest flips an "approved" request back to "pending".
// Best-effort revert used only when the accept-path's cancellation execution
// fails after winning the CAS gate, so the request is not stuck approved on
// a non-cancelled job.
func (s *MongoDB) ReopenCancellationRequest(ctx context.Context, id string) error {
	res, err := s.jobs.UpdateOne(ctx,
		bson.M{
			"_id":                         id,
			"cancellation_request_status": "approved",
		},
		bson.M{"$set": bson.M{
			"cancellation_request_status": "pending",
			"updated_at":                  time.Now().UTC(),
		}})
	if err != nil {
		return fmt.Errorf("store: reopen cancellation request: %w", err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("cancellation_request_state_changed: job %q has no approved cancellation request to reopen", id)
	}
	return nil
}

// ClearCancellationRequest wipes all cancellation-request fields. Used
// best-effort after a direct cancellation so a cancelled job never keeps a
// stale "pending" request.
func (s *MongoDB) ClearCancellationRequest(ctx context.Context, id string) error {
	_, err := s.jobs.UpdateOne(ctx,
		bson.M{"_id": id},
		bson.M{"$set": bson.M{
			"cancellation_request_reason": "",
			"cancellation_requested_at":   nil,
			"cancellation_request_status": "",
			"updated_at":                  time.Now().UTC(),
		}})
	if err != nil {
		return fmt.Errorf("store: clear cancellation request: %w", err)
	}
	return nil
}

// ExpireCancellationRequest releases one employee's assignment
// after the request deadline passes WITHOUT cancelling the trip: status
// returns to pending_dispatch with the departed courier excluded from the
// next cascade round, negotiation leftovers cleared (AcceptJobOffer
// recomputes suggested price and re-locks escrow but never overwrites a
// stale agreed_price), locked escrow zeroed (the wallet leg already ran via
// RollbackEscrow), and the request marked expired with its reason kept.
func (s *MongoDB) ExpireCancellationRequest(ctx context.Context, id string, excludedOfferedIDs []string, hist ...models.JobStatusHistoryEntry) error {
	filter := bson.M{
		"_id":                         id,
		"status":                      bson.M{"$in": []models.JobStatus{models.JobStatusActive, models.JobStatusAwaitingPriceResponse}},
		"cancellation_request_status": "pending",
	}
	res, err := s.jobs.UpdateOne(ctx, filter, withHistory(
		bson.M{"$set": bson.M{
			"status":                      models.JobStatusPendingDispatch,
			"sub_status":                  "",
			"employee_id":                 "",
			"current_offered_employee_id": "",
			"offer_expires_at":            nil,
			"offered_employee_ids":        excludedOfferedIDs,
			"proposed_price":              nil,
			"proposed_by":                 "",
			"agreed_price":                nil,
			"price_proposal_expires_at":   nil,
			"assigned_employee_location":  nil,
			"locked_escrow_amount":        0,
			"cancellation_request_status": "expired",
			"updated_at":                  time.Now().UTC(),
		}},
		historyPush(hist...)))
	if err != nil {
		return fmt.Errorf("store: expire cancellation request: %w", err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("cancellation_request_state_changed: job %q has no pending cancellation request in an assignable status", id)
	}
	return nil
}

func (s *MongoDB) UpdateJobAgreedPrice(ctx context.Context, id string, agreedPrice *float64, status models.JobStatus, hist ...models.JobStatusHistoryEntry) error {
	filter := bson.M{
		"_id":    id,
		"status": models.JobStatusAwaitingPriceResponse,
	}
	setDoc := bson.M{
		"agreed_price": agreedPrice,
		"status":       status,
		"updated_at":   time.Now().UTC(),
	}
	// ADR-0028 §2.9: the transport job's price agreement activates the job —
	// the agreeing entry carries heading_to_pickup into the column.
	if status == models.JobStatusActive {
		for _, e := range hist {
			if e.SubStatus != "" {
				setDoc["sub_status"] = e.SubStatus
				break
			}
		}
	}
	res, err := s.jobs.UpdateOne(ctx, filter, withHistory(
		bson.M{"$set": setDoc},
		historyPush(hist...)))
	if err != nil {
		return fmt.Errorf("store: update job agreed price: %w", err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("job_state_changed: job %q not in status awaiting_price_response", id)
	}
	return nil
}

func (s *MongoDB) UpdateJobCancellation(ctx context.Context, id string, status models.JobStatus, reason string, hist ...models.JobStatusHistoryEntry) error {
	filter := bson.M{
		"_id":    id,
		"status": models.JobStatusAwaitingPriceResponse,
	}
	res, err := s.jobs.UpdateOne(ctx, filter, withHistory(
		bson.M{"$set": bson.M{
			"status":              status,
			"sub_status":          "",
			"cancellation_reason": reason,
			"updated_at":          time.Now().UTC(),
		}},
		historyPush(hist...)))
	if err != nil {
		return fmt.Errorf("store: update job cancellation: %w", err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("job_state_changed: job %q not in status awaiting_price_response", id)
	}
	return nil
}

// AdvanceJobOffer atomically updates the offered employee on a pending_dispatch job using CAS.
func (s *MongoDB) AdvanceJobOffer(ctx context.Context, jobID, oldOfferedEmpID, newOfferedEmpID string, newExpiry *time.Time, newOfferedIDs []string, hist ...models.JobStatusHistoryEntry) error {
	filter := bson.M{
		"_id":    jobID,
		"status": models.JobStatusPendingDispatch,
	}
	if oldOfferedEmpID != "" {
		filter["current_offered_employee_id"] = oldOfferedEmpID
	}
	update := bson.M{
		"$set": bson.M{
			"current_offered_employee_id": newOfferedEmpID,
			"offer_expires_at":            newExpiry,
			"offered_employee_ids":        newOfferedIDs,
			"updated_at":                  time.Now().UTC(),
		},
	}
	res, err := s.jobs.UpdateOne(ctx, filter, withHistory(update, historyPush(hist...)))
	if err != nil {
		return fmt.Errorf("store: advance job offer: %w", err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("job_state_changed: job %q not in pending_dispatch with expected offer", jobID)
	}
	return nil
}

// SetJobUnavailable transitions a pending_dispatch job to unavailable when the cascade is exhausted.
func (s *MongoDB) SetJobUnavailable(ctx context.Context, jobID, oldOfferedEmpID string, offeredIDs []string, hist ...models.JobStatusHistoryEntry) error {
	filter := bson.M{
		"_id":    jobID,
		"status": models.JobStatusPendingDispatch,
	}
	if oldOfferedEmpID != "" {
		filter["current_offered_employee_id"] = oldOfferedEmpID
	}
	update := bson.M{
		"$set": bson.M{
			"status":                      models.JobStatusUnavailable,
			"current_offered_employee_id": "",
			"offer_expires_at":            nil,
			"offered_employee_ids":        offeredIDs,
			"updated_at":                  time.Now().UTC(),
		},
	}
	res, err := s.jobs.UpdateOne(ctx, filter, withHistory(update, historyPush(hist...)))
	if err != nil {
		return fmt.Errorf("store: set job unavailable: %w", err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("job_state_changed: job %q not in pending_dispatch", jobID)
	}
	return nil
}

// AcceptJobOffer atomically claims a pending_dispatch offer using CAS.
func (s *MongoDB) AcceptJobOffer(ctx context.Context, jobID, employeeID string, nextStatus models.JobStatus, bookedDist, distanceKM float64, durationMin int, distanceSource string, empLoc *models.Location, tripPrice float64, suggestedPrice *float64, lockedEscrow float64, etaMinutes int, hist ...models.JobStatusHistoryEntry) error {
	filter := bson.M{
		"_id":                         jobID,
		"status":                      models.JobStatusPendingDispatch,
		"current_offered_employee_id": employeeID,
	}
	setDoc := bson.M{
		"status":                      nextStatus,
		"employee_id":                 employeeID,
		"current_offered_employee_id": "",
		"offer_expires_at":            nil,
		"booked_distance":             bookedDist,
		"assigned_employee_location":  empLoc,
		"updated_at":                  time.Now().UTC(),
	}
	if distanceSource != "" {
		setDoc["distance_km"] = distanceKM
		setDoc["duration_min"] = durationMin
		setDoc["distance_source"] = distanceSource
	}
	if tripPrice > 0 {
		setDoc["trip_price"] = tripPrice
	}
	if suggestedPrice != nil {
		setDoc["suggested_price"] = *suggestedPrice
	}
	if lockedEscrow > 0 {
		setDoc["locked_escrow_amount"] = lockedEscrow
	}
	// ADR-0028 §2.9: the accept-time ETA snapshot (courier -> pickup).
	if etaMinutes > 0 {
		setDoc["estimated_duration_minutes"] = etaMinutes
	}
	// ADR-0028 §2.9: entering active carries heading_to_pickup from the
	// acceptance entry (delivery); transport activates later via the price
	// agreement, so awaiting_price_response gets no sub_status.
	if nextStatus == models.JobStatusActive {
		for _, e := range hist {
			if e.SubStatus != "" {
				setDoc["sub_status"] = e.SubStatus
				break
			}
		}
	}
	res, err := s.jobs.UpdateOne(ctx, filter, withHistory(bson.M{"$set": setDoc}, historyPush(hist...)))
	if err != nil {
		return fmt.Errorf("store: accept job offer: %w", err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("job_state_changed: offer for job %q is no longer valid for employee %s", jobID, employeeID)
	}
	return nil
}

// PickupJob records the courier's physical pickup mid-job (ADR-0028 §2.9):
// CAS from {active, heading_to_pickup} to {active, picked_up}. The courier
// must still be the assigned employee. Returns a job_state_changed error
// when the job is no longer in the heading_to_pickup window.
func (s *MongoDB) PickupJob(ctx context.Context, jobID, courierID string, etaMinutes int, hist ...models.JobStatusHistoryEntry) error {
	res, err := s.jobs.UpdateOne(ctx,
		bson.M{
			"_id":         jobID,
			"status":      models.JobStatusActive,
			"sub_status":  models.SubStatusHeadingToPickup,
			"employee_id": courierID,
		},
		withHistory(
			bson.M{"$set": v2PickupSetDoc(etaMinutes)},
			historyPush(hist...)))
	if err != nil {
		return fmt.Errorf("store: pickup job: %w", err)
	}
	if res.MatchedCount == 0 {
		job := s.GetJob(ctx, jobID)
		if job == nil {
			return fmt.Errorf("job_not_found: job %q not found", jobID)
		}
		if job.EmployeeID != courierID {
			return fmt.Errorf("access_denied: courier %s is not the assigned employee", courierID)
		}
		if job.SubStatus == models.SubStatusPickedUp {
			return fmt.Errorf("already_picked_up: job %q was already picked up", jobID)
		}
		return fmt.Errorf("job_state_changed: job %q is not in the heading_to_pickup window (status %s, sub_status %s)", jobID, job.Status, job.SubStatus)
	}
	return nil
}

// v2PickupSetDoc is the pickup CAS $set: sub_status advances to picked_up
// and the ETA re-snapshots for the remaining leg (ADR-0028 §2.10).
func v2PickupSetDoc(etaMinutes int) bson.M {
	set := bson.M{"sub_status": models.SubStatusPickedUp, "updated_at": time.Now().UTC()}
	if etaMinutes > 0 {
		set["estimated_duration_minutes"] = etaMinutes
	}
	return set
}

// CancelJobOnEscrowFailure atomically transitions a job from pending_dispatch to cancelled
// when escrow locking fails (e.g. owner insolvent) so the cascade is stopped immediately (F-05).
func (s *MongoDB) CancelJobOnEscrowFailure(ctx context.Context, jobID, reason string, hist ...models.JobStatusHistoryEntry) error {
	filter := bson.M{
		"_id":    jobID,
		"status": models.JobStatusPendingDispatch,
	}
	update := bson.M{
		"$set": bson.M{
			"status":                      models.JobStatusCancelled,
			"cancellation_reason":         reason,
			"current_offered_employee_id": "",
			"offer_expires_at":            nil,
			"updated_at":                  time.Now().UTC(),
		},
	}
	res, err := s.jobs.UpdateOne(ctx, filter, withHistory(update, historyPush(hist...)))
	if err != nil {
		return fmt.Errorf("store: cancel job on escrow failure: %w", err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("job %s not in pending_dispatch", jobID)
	}
	return nil
}

// GetExpiredDispatchJobs finds all pending_dispatch jobs whose offer has expired.
func (s *MongoDB) GetExpiredDispatchJobs(ctx context.Context, now time.Time) ([]*models.Job, error) {
	filter := bson.M{
		"status": models.JobStatusPendingDispatch,
		"offer_expires_at": bson.M{
			"$ne":  nil,
			"$lte": now,
		},
	}
	cursor, err := s.jobs.Find(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("store: query expired dispatch jobs: %w", err)
	}
	defer cursor.Close(ctx)
	var jobs []*models.Job
	if err := cursor.All(ctx, &jobs); err != nil {
		return nil, fmt.Errorf("store: decode expired dispatch jobs: %w", err)
	}
	return jobs, nil
}

func (s *MongoDB) GetServiceByID(ctx context.Context, id string) *models.Service {
	var svc models.Service
	if err := s.services.FindOne(ctx, bson.M{"_id": id}).Decode(&svc); err != nil {
		return nil
	}
	return &svc
}

// ---------------------------------------------------------------------------
// Financial: Wallet & Ledger
// ---------------------------------------------------------------------------

func (s *MongoDB) GetOrCreateWallet(ctx context.Context, tenantID string) (*models.Wallet, error) {
	var w models.Wallet
	err := s.wallets.FindOne(ctx, bson.M{"tenant_id": tenantID}).Decode(&w)
	if err == nil {
		return &w, nil
	}
	w = models.Wallet{
		ID: fmt.Sprintf("wallet-%s", tenantID), TenantID: tenantID, UpdatedAt: time.Now().UTC(),
	}
	if _, err := s.wallets.InsertOne(ctx, w); err != nil {
		if mongo.IsDuplicateKeyError(err) {
			_ = s.wallets.FindOne(ctx, bson.M{"tenant_id": tenantID}).Decode(&w)
			return &w, nil
		}
		return nil, err
	}
	return &w, nil
}

func (s *MongoDB) GetWallet(ctx context.Context, tenantID string) *models.Wallet {
	var w models.Wallet
	if err := s.wallets.FindOne(ctx, bson.M{"tenant_id": tenantID}).Decode(&w); err != nil {
		return nil
	}
	return &w
}

// ---------------------------------------------------------------------------
// Collision-proof record ID generation
// ---------------------------------------------------------------------------

// newRecordID generates a collision-proof unique ID for persisted records
// (ledger entries, payout requests) as "<prefix>-<16 hex chars><suffix>".
//
// The previous scheme, fmt.Sprintf("tx-%d", time.Now().UnixNano()), collides
// whenever two concurrent operations read the clock in the same nanosecond;
// since TransactionLedger.ID maps to _id, the loser's InsertOne fails with a
// duplicate-key error and several write paths only log it — silently dropping
// the immutable audit entry for a real money movement. 8 random bytes give a
// 2^-64 per-pair collision probability, matching handlers.generateID.
func newRecordID(prefix, suffix string) string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		// Last-resort fallback; crypto/rand does not fail on supported platforms.
		return fmt.Sprintf("%s-fallback-%d%s", prefix, time.Now().UnixNano(), suffix)
	}
	return prefix + "-" + hex.EncodeToString(b) + suffix
}

// ErrInvalidAmount is returned by the wallet operations for an amount that is
// negative or not a finite number, whatever the caller checked before.
var ErrInvalidAmount = errors.New("store: invalid amount")

func checkAmount(amount float64) error {
	if !models.ValidAmount(amount) {
		return ErrInvalidAmount
	}
	return nil
}

func (s *MongoDB) Deposit(ctx context.Context, tenantID string, amount float64) error {
	if err := checkAmount(amount); err != nil {
		return err
	}
	if _, err := s.GetOrCreateWallet(ctx, tenantID); err != nil {
		return err
	}
	// Atomic increment returning updated document (Q4 audit fix)
	opts := options.FindOneAndUpdate().SetReturnDocument(options.After)
	var updated models.Wallet
	err := s.wallets.FindOneAndUpdate(ctx,
		bson.M{"tenant_id": tenantID},
		bson.M{
			"$inc": bson.M{"total_balance": amount, "withdrawable_balance": amount},
			"$set": bson.M{"updated_at": time.Now().UTC()},
		},
		opts,
	).Decode(&updated)
	if err != nil {
		return err
	}
	balAfter := updated.TotalBalance
	balBefore := balAfter - amount
	if _, err := s.ledger.InsertOne(ctx, models.TransactionLedger{
		ID: newRecordID("tx", ""), TenantID: tenantID, Type: models.TxDeposit,
		Amount: amount, BalanceBefore: balBefore, BalanceAfter: balAfter,
		Description: "wallet deposit", Timestamp: time.Now().UTC(),
	}); err != nil {
		logsafe.Printf("[ERROR] failed to insert transaction ledger: %v", err)
	}
	return nil
}

// LockEscrow atomically moves funds from WithdrawableBalance to EscrowBalance.
func (s *MongoDB) LockEscrow(ctx context.Context, tenantID, jobID string, amount float64) error {
	if err := checkAmount(amount); err != nil {
		return err
	}
	if _, err := s.GetOrCreateWallet(ctx, tenantID); err != nil {
		return err
	}
	// Atomic decrement returning updated document (Q4 audit fix)
	opts := options.FindOneAndUpdate().SetReturnDocument(options.After)
	var updated models.Wallet
	err := s.wallets.FindOneAndUpdate(ctx,
		bson.M{"tenant_id": tenantID, "withdrawable_balance": bson.M{"$gte": amount}},
		bson.M{
			"$inc": bson.M{"escrow_balance": amount, "withdrawable_balance": -amount},
			"$set": bson.M{"updated_at": time.Now().UTC()},
		},
		opts,
	).Decode(&updated)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return fmt.Errorf("escrow lock failed: race condition or insufficient funds")
		}
		return err
	}
	balAfter := updated.WithdrawableBalance
	balBefore := balAfter + amount
	if _, err := s.ledger.InsertOne(ctx, models.TransactionLedger{
		ID: newRecordID("tx", ""), TenantID: tenantID, JobID: jobID,
		Type: models.TxEscrowLock, Amount: amount,
		BalanceBefore: balBefore, BalanceAfter: balAfter,
		Description: fmt.Sprintf("escrow lock for job %s", jobID), Timestamp: time.Now().UTC(),
	}); err != nil {
		logsafe.Printf("[ERROR] failed to insert transaction ledger: %v", err)
	}
	return nil
}

// ReleaseEscrowWithSplit handles job completion for electronic payments: releases 100% of escrow to owner withdrawable_balance (0% platform commission per ADR-0017).
func (s *MongoDB) ReleaseEscrowWithSplit(ctx context.Context, tenantID, jobID string, amount float64, hist ...models.JobStatusHistoryEntry) error {
	if err := checkAmount(amount); err != nil {
		return err
	}
	netAmount := amount
	now := time.Now().UTC()

	// ADR-0028: the completion history entry rides the job-status update of
	// the release, not the wallet/ledger steps, and stays out of the revert
	// closures (entries are informational; the fallback revert path is the
	// pre-existing rare-failure mode).
	var push bson.M
	if len(hist) > 0 && hist[0].Status != "" {
		push = historyPush(hist...)
	}

	runTx := func(sc context.Context, isFallback bool) error {
		if isFallback {
			logsafe.Printf("[ESCROW] ⚠ non-transactional fallback in use — mid-sequence failure risk for job %s", jobID)
		}

		// Atomic check and deduct against that job's own locked amount by updating the job document.
		// status must be JobStatusActive and locked_escrow_amount >= amount.
		resJob, err := s.jobs.UpdateOne(sc,
			bson.M{
				"_id":                  jobID,
				"status":               bson.M{"$in": []models.JobStatus{models.JobStatusActive, models.JobStatusEscrowReconciliationRequired}},
				"locked_escrow_amount": bson.M{"$gte": amount},
			},
			withHistory(
				bson.M{
					"$inc": bson.M{"locked_escrow_amount": -amount},
					"$set": bson.M{"status": models.JobStatusCompleted, "sub_status": "", "updated_at": now},
				}, push))
		if err != nil {
			return fmt.Errorf("failed to update job escrow/status: %w", err)
		}
		if resJob.MatchedCount == 0 {
			return fmt.Errorf("escrow release failed: job %s is not active or has insufficient locked escrow", jobID)
		}

		revertJob := func() {
			if isFallback {
				_, _ = s.jobs.UpdateOne(sc, bson.M{"_id": jobID}, bson.M{
					"$inc": bson.M{"locked_escrow_amount": amount},
					"$set": bson.M{"status": models.JobStatusActive, "updated_at": time.Now().UTC()},
				})
			}
		}

		// Atomic: deduct escrow, credit withdrawable with 100% net amount (0% fee).
		res, err := s.wallets.UpdateOne(sc,
			bson.M{"tenant_id": tenantID, "escrow_balance": bson.M{"$gte": amount}},
			bson.M{
				"$inc": bson.M{"escrow_balance": -amount, "withdrawable_balance": netAmount},
				"$set": bson.M{"updated_at": now},
			})
		if err != nil || res.MatchedCount == 0 {
			revertJob()
			if err != nil {
				return err
			}
			return fmt.Errorf("escrow release failed: insufficient escrow balance")
		}

		revertTenantWallet := func() {
			if isFallback {
				_, _ = s.wallets.UpdateOne(sc, bson.M{"tenant_id": tenantID}, bson.M{
					"$inc": bson.M{"escrow_balance": amount, "withdrawable_balance": -netAmount},
					"$set": bson.M{"updated_at": time.Now().UTC()},
				})
				revertJob()
			}
		}

		if isFallback && s.releaseEscrowBeforePlatformWalletHook != nil {
			if err := s.releaseEscrowBeforePlatformWalletHook(sc); err != nil {
				revertTenantWallet()
				return err
			}
		}

		// Ledger entries.
		entries := []interface{}{
			models.TransactionLedger{
				ID: newRecordID("tx", "-release"), TenantID: tenantID, JobID: jobID,
				Type: models.TxEscrowRelease, Amount: amount, Description: "escrow released (0% platform commission)", Timestamp: now,
			},
			models.TransactionLedger{
				ID: newRecordID("tx", "-payout"), TenantID: tenantID, JobID: jobID,
				Type: models.TxPayout, Amount: netAmount, Description: "100% net payout to tenant owner", Timestamp: now,
			},
		}
		_, err = s.ledger.InsertMany(sc, entries)
		if err != nil {
			revertTenantWallet()
			return err
		}
		return nil
	}

	session, err := s.client.StartSession()
	if err != nil {
		return runTx(ctx, true)
	}
	defer session.EndSession(ctx)

	err = mongo.WithSession(ctx, session, func(sc context.Context) error {
		if err := session.StartTransaction(); err != nil {
			return err
		}
		if err := runTx(sc, false); err != nil {
			_ = session.AbortTransaction(sc)
			return err
		}
		return session.CommitTransaction(sc)
	})

	if err != nil && (strings.Contains(err.Error(), "Transaction numbers") || strings.Contains(err.Error(), "replica set")) {
		return runTx(ctx, true)
	}
	return err
}

// CompleteCODJob updates job status to completed for Cash-on-Delivery jobs
// with zero wallet mutation, persisting the actually-collected cash amount in
// the same atomic status flip so the collection record can never diverge from
// the completion event. A non-nil review (ADR-0007 under-distance flag,
// FIX-COD-RECON) is written in the same update.
func (s *MongoDB) CompleteCODJob(ctx context.Context, jobID string, cashAmount float64, review *models.DistanceReview, hist ...models.JobStatusHistoryEntry) error {
	set := bson.M{"status": models.JobStatusCompleted, "sub_status": "", "actual_cash_amount": cashAmount, "updated_at": time.Now().UTC()}
	if review != nil {
		set["distance_review"] = review
	}
	resJob, err := s.jobs.UpdateOne(ctx,
		bson.M{
			"_id":    jobID,
			"status": bson.M{"$in": []models.JobStatus{models.JobStatusActive, models.JobStatusEscrowReconciliationRequired}},
		},
		withHistory(bson.M{"$set": set}, historyPush(hist...)))
	if err != nil {
		return fmt.Errorf("failed to update COD job status: %w", err)
	}
	if resJob.MatchedCount == 0 {
		return fmt.Errorf("COD job completion failed: job %s is not active or reconciliation required", jobID)
	}
	return nil
}

// CreatePayoutRequest creates a new payout/withdrawal request for an owner, deducting the requested amount from withdrawable_balance.
func (s *MongoDB) CreatePayoutRequest(ctx context.Context, tenantID string, input models.CreatePayoutRequestInput) (*models.PayoutRequest, error) {
	if input.Amount <= 0 {
		return nil, fmt.Errorf("invalid payout amount: must be greater than 0")
	}
	if strings.TrimSpace(input.PayoutMethod) == "" {
		return nil, fmt.Errorf("payout_method is required")
	}

	w, err := s.GetOrCreateWallet(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if w.WithdrawableBalance < input.Amount {
		return nil, fmt.Errorf("insufficient withdrawable balance: have %.2f, need %.2f", w.WithdrawableBalance, input.Amount)
	}

	now := time.Now().UTC()
	payoutID := newRecordID("payout", "")

	// Atomically deduct amount from withdrawable_balance and total_balance (Q4 audit fix)
	opts := options.FindOneAndUpdate().SetReturnDocument(options.After)
	var updated models.Wallet
	err = s.wallets.FindOneAndUpdate(ctx,
		bson.M{"tenant_id": tenantID, "withdrawable_balance": bson.M{"$gte": input.Amount}},
		bson.M{
			"$inc": bson.M{"withdrawable_balance": -input.Amount, "total_balance": -input.Amount},
			"$set": bson.M{"updated_at": now},
		},
		opts,
	).Decode(&updated)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, fmt.Errorf("payout request failed: insufficient withdrawable balance")
		}
		return nil, fmt.Errorf("failed to update wallet balance for payout: %w", err)
	}

	balAfter := updated.WithdrawableBalance
	balBefore := balAfter + input.Amount

	payoutReq := &models.PayoutRequest{
		ID:             payoutID,
		TenantID:       tenantID,
		Amount:         input.Amount,
		Status:         models.PayoutStatusRequested,
		PayoutMethod:   input.PayoutMethod,
		AccountDetails: input.AccountDetails,
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	if _, err := s.payoutRequests.InsertOne(ctx, payoutReq); err != nil {
		// Revert wallet deduction if insert fails
		_, _ = s.wallets.UpdateOne(ctx, bson.M{"tenant_id": tenantID}, bson.M{
			"$inc": bson.M{"withdrawable_balance": input.Amount, "total_balance": input.Amount},
			"$set": bson.M{"updated_at": time.Now().UTC()},
		})
		return nil, fmt.Errorf("failed to record payout request: %w", err)
	}

	// Insert transaction ledger record
	if _, err := s.ledger.InsertOne(ctx, models.TransactionLedger{
		ID:            newRecordID("tx", "-payout-req"),
		TenantID:      tenantID,
		Type:          models.TxPayout,
		Amount:        input.Amount,
		BalanceBefore: balBefore,
		BalanceAfter:  balAfter,
		Description:   fmt.Sprintf("payout request %s (%s)", payoutID, input.PayoutMethod),
		Timestamp:     now,
	}); err != nil {
		logsafe.Printf("[ERROR] failed to insert transaction ledger for payout request: %v", err)
	}

	return payoutReq, nil
}

// GetPayoutRequests returns all payout requests for a tenant owner ordered by creation time descending.
func (s *MongoDB) GetPayoutRequests(ctx context.Context, tenantID string) ([]*models.PayoutRequest, error) {
	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}})
	cursor, err := s.payoutRequests.Find(ctx, bson.M{"tenant_id": tenantID}, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to query payout requests: %w", err)
	}
	defer cursor.Close(ctx)

	var requests []*models.PayoutRequest
	if err := cursor.All(ctx, &requests); err != nil {
		return nil, fmt.Errorf("failed to decode payout requests: %w", err)
	}
	return requests, nil
}

// Read-pagination bounds shared by list endpoints. Server-side defaults cap
// every page so no read can materialize an unbounded result set; clients may
// lower limit / advance offset but can never exceed the hard caps.
const (
	DefaultLedgerPage  int64 = 100
	MaxLedgerPage      int64 = 500
	DefaultRatingsPage int64 = 50
	MaxRatingsPage     int64 = 200
)

// clampPage normalizes caller-supplied paging arguments.
func clampPage(limit, offset, def, max int64) (int64, int64) {
	if limit <= 0 {
		limit = def
	}
	if limit > max {
		limit = max
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

func (s *MongoDB) GetLedger(ctx context.Context, tenantID string, limit, offset int64) []models.TransactionLedger {
	if s == nil || s.ledger == nil {
		return nil
	}
	limit, offset = clampPage(limit, offset, DefaultLedgerPage, MaxLedgerPage)
	opts := options.Find().SetSort(bson.D{{Key: "timestamp", Value: -1}}).SetLimit(limit).SetSkip(offset)
	cursor, err := s.ledger.Find(ctx, bson.M{"tenant_id": tenantID}, opts)
	if err != nil {
		return nil
	}
	defer cursor.Close(ctx)
	var entries []models.TransactionLedger
	if err := cursor.All(ctx, &entries); err != nil {
		logsafe.Printf("[ERROR] failed to decode ledger entries: %v", err)
	}
	return entries
}

func (s *MongoDB) GetPlatformConfig(ctx context.Context) *models.PlatformConfig {
	var cfg models.PlatformConfig
	if err := s.platConfig.FindOne(ctx, bson.M{"_id": "global"}).Decode(&cfg); err != nil {
		return nil
	}
	return &cfg
}

// UpsertPlatformConfig replaces the global platform configuration document.
// Mirrors UpsertSubscription: upsert on the fixed "global" document ID.
func (s *MongoDB) UpsertPlatformConfig(ctx context.Context, cfg *models.PlatformConfig) error {
	if cfg.ID == "" {
		cfg.ID = "global"
	}
	opts := options.Replace().SetUpsert(true)
	_, err := s.platConfig.ReplaceOne(ctx, bson.M{"_id": cfg.ID}, cfg, opts)
	return err
}

// ---------------------------------------------------------------------------
// Seed data
// ---------------------------------------------------------------------------

func seedServices() []models.Service {
	raw := []struct {
		id, name, cat string
		bp, tbp, tppk float64
		lat, lon      float64
	}{
		{"svc-001", "Home Cleaning", "Cleaning", 45, 40, 2.5, 30.0444, 31.2357},
		{"svc-002", "Office Deep Clean", "Cleaning", 120, 100, 5.0, 30.0500, 31.2400},
		{"svc-003", "Plumbing Repair", "Maintenance", 75, 65, 3.0, 30.0600, 31.2200},
		{"svc-004", "Electrical Wiring", "Maintenance", 90, 80, 4.0, 30.0800, 31.2100},
		{"svc-005", "Lawn Mowing", "Gardening", 35, 30, 1.5, 30.1000, 31.3000},
		{"svc-006", "Tree Trimming", "Gardening", 60, 50, 2.0, 30.1200, 31.3200},
		{"svc-007", "AC Maintenance", "HVAC", 110, 95, 3.5, 31.2001, 29.9187},
		{"svc-008", "Pest Control", "Cleaning", 55, 45, 2.0, 31.2100, 29.9250},
		{"svc-009", "Painting", "Renovation", 200, 180, 6.0, 29.9792, 31.1342},
		{"svc-010", "Furniture Assembly", "Maintenance", 40, 35, 1.0, 30.0444, 31.2360},
	}
	svcs := make([]models.Service, len(raw))
	for i, r := range raw {
		svcs[i] = models.Service{
			ID: r.id, Name: r.name, Category: r.cat, BasePrice: r.bp,
			TenantBasePrice: r.tbp, TenantPricePerKM: r.tppk,
			Latitude: r.lat, Longitude: r.lon, TenantID: "seed",
			Location: models.NewGeoJSONPoint(r.lat, r.lon),
		}
	}
	return svcs
}

// ---------------------------------------------------------------------------
// Haversine (used for distance in results, filtering done by MongoDB)
// ---------------------------------------------------------------------------

func haversineKm(lat1, lon1, lat2, lon2 float64) float64 {
	const R = 6371.0
	dLat := (lat2 - lat1) * math.Pi / 180
	dLon := (lon2 - lon1) * math.Pi / 180
	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(lat1*math.Pi/180)*math.Cos(lat2*math.Pi/180)*
			math.Sin(dLon/2)*math.Sin(dLon/2)
	return R * 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}

// GetSubscription returns the subscription for a tenant.
func (s *MongoDB) GetSubscription(ctx context.Context, tenantID string) *models.Subscription {
	var sub models.Subscription
	err := s.subscriptions.FindOne(ctx, bson.M{"tenant_id": tenantID}).Decode(&sub)
	if err != nil {
		return nil
	}
	return &sub
}

// GetSubscriptionByID returns the subscription by its document ID.
func (s *MongoDB) GetSubscriptionByID(ctx context.Context, id string) *models.Subscription {
	var sub models.Subscription
	err := s.subscriptions.FindOne(ctx, bson.M{"_id": id}).Decode(&sub)
	if err != nil {
		return nil
	}
	return &sub
}

// UpsertSubscription atomically inserts or updates a subscription.
// Uses an atomic UpdateOne with $setOnInsert for _id and $set for mutable fields,
// eliminating race conditions where concurrent upserts would trigger MongoDB immutable _id write errors.
func (s *MongoDB) UpsertSubscription(ctx context.Context, sub *models.Subscription) error {
	now := time.Now().UTC()
	subID := sub.ID
	if subID == "" {
		subID = newRecordID("sub", "")
	}
	startedAt := sub.StartedAt
	if startedAt.IsZero() {
		startedAt = now
	}

	setDoc := bson.M{
		"tier":       sub.Tier,
		"started_at": startedAt,
		"updated_at": now,
	}
	if !sub.ExpiresAt.IsZero() {
		setDoc["expires_at"] = sub.ExpiresAt
	}
	if sub.Reason != "" {
		setDoc["reason"] = sub.Reason
	}
	if sub.ActivatedBy != "" {
		setDoc["activated_by"] = sub.ActivatedBy
	}
	if sub.RevokedBy != "" {
		setDoc["revoked_by"] = sub.RevokedBy
	}

	setOnInsert := bson.M{
		"_id":       subID,
		"tenant_id": sub.TenantID,
	}

	opts := options.UpdateOne().SetUpsert(true)
	res, err := s.subscriptions.UpdateOne(ctx,
		bson.M{"tenant_id": sub.TenantID},
		bson.M{
			"$set":         setDoc,
			"$setOnInsert": setOnInsert,
		},
		opts,
	)
	if err != nil {
		return err
	}
	if res.UpsertedID != nil {
		if idStr, ok := res.UpsertedID.(string); ok {
			sub.ID = idStr
		}
	} else if sub.ID == "" {
		var existing models.Subscription
		if err := s.subscriptions.FindOne(ctx, bson.M{"tenant_id": sub.TenantID}).Decode(&existing); err == nil {
			sub.ID = existing.ID
		}
	}
	return nil
}

// ListSubscriptions returns paginated subscriptions, optionally filtered by status or search (ADR-0023).
func (s *MongoDB) ListSubscriptions(ctx context.Context, status string, search string, page, limit int64) ([]models.Subscription, int64, error) {
	if page < 1 {
		page = 1
	}
	if limit < 1 || limit > 100 {
		limit = 20
	}
	skip := (page - 1) * limit

	filter := bson.M{}
	if status != "" {
		filter["tier"] = status
	}
	if search != "" {
		escapedSearch := regexp.QuoteMeta(search)
		filter["$or"] = []bson.M{
			{"tenant_id": bson.M{"$regex": escapedSearch, "$options": "i"}},
			{"_id": bson.M{"$regex": escapedSearch, "$options": "i"}},
			{"reason": bson.M{"$regex": escapedSearch, "$options": "i"}},
		}
	}

	total, err := s.subscriptions.CountDocuments(ctx, filter)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count subscriptions: %w", err)
	}

	opts := options.Find().
		SetSort(bson.D{{Key: "started_at", Value: -1}}).
		SetSkip(skip).
		SetLimit(limit)

	cursor, err := s.subscriptions.Find(ctx, filter, opts)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to query subscriptions: %w", err)
	}
	defer cursor.Close(ctx)

	var subs []models.Subscription
	if err := cursor.All(ctx, &subs); err != nil {
		return nil, 0, fmt.Errorf("failed to decode subscriptions: %w", err)
	}
	if subs == nil {
		subs = []models.Subscription{}
	}
	return subs, total, nil
}

// ListSubscriptionQueue returns subscriptions in PlanPendingPayment status, ordered oldest first (started_at ASC).
func (s *MongoDB) ListSubscriptionQueue(ctx context.Context, page, limit int64) ([]models.Subscription, int64, error) {
	if page < 1 {
		page = 1
	}
	if limit < 1 || limit > 100 {
		limit = 20
	}
	skip := (page - 1) * limit

	filter := bson.M{
		"tier": models.PlanPendingPayment,
	}

	total, err := s.subscriptions.CountDocuments(ctx, filter)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count pending subscriptions: %w", err)
	}

	opts := options.Find().
		SetSort(bson.D{{Key: "started_at", Value: 1}}).
		SetSkip(skip).
		SetLimit(limit)

	cursor, err := s.subscriptions.Find(ctx, filter, opts)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to query pending subscriptions: %w", err)
	}
	defer cursor.Close(ctx)

	var subs []models.Subscription
	if err := cursor.All(ctx, &subs); err != nil {
		return nil, 0, fmt.Errorf("failed to decode pending subscriptions: %w", err)
	}
	if subs == nil {
		subs = []models.Subscription{}
	}
	return subs, total, nil
}

// AdminActivateSubscription atomically activates a subscription to PlanPaid with durationDays expiry (ADR-0023).
func (s *MongoDB) AdminActivateSubscription(ctx context.Context, tenantID, subscriptionID string, durationDays int, reviewerID string) (*models.Subscription, error) {
	if durationDays <= 0 {
		durationDays = 30
	}
	now := time.Now().UTC()
	expiresAt := now.AddDate(0, 0, durationDays)

	filter := bson.M{}
	checkFilter := bson.M{}
	if tenantID != "" {
		filter["tenant_id"] = tenantID
		checkFilter["tenant_id"] = tenantID
	} else if subscriptionID != "" {
		filter["_id"] = subscriptionID
		checkFilter["_id"] = subscriptionID
	} else {
		return nil, fmt.Errorf("tenant_id or subscription_id is required")
	}

	// CAS: only activate if tier is pending_payment, free, or cancelled (not already paid)
	filter["tier"] = bson.M{"$ne": models.PlanPaid}

	update := bson.M{
		"$set": bson.M{
			"tier":         models.PlanPaid,
			"started_at":   now,
			"expires_at":   expiresAt,
			"activated_by": reviewerID,
			"updated_at":   now,
		},
	}

	opts := options.FindOneAndUpdate().SetReturnDocument(options.After)
	res := s.subscriptions.FindOneAndUpdate(ctx, filter, update, opts)
	if res.Err() != nil {
		if res.Err() == mongo.ErrNoDocuments {
			var existing models.Subscription
			if err := s.subscriptions.FindOne(ctx, checkFilter).Decode(&existing); err == nil {
				if existing.Tier == models.PlanPaid {
					return nil, fmt.Errorf("subscription for tenant %s is already active (PlanPaid)", existing.TenantID)
				}
			}
			// If subscription doesn't exist yet and tenantID was provided, insert fresh active subscription
			if tenantID != "" {
				newSub := models.Subscription{
					ID:          newRecordID("sub", ""),
					TenantID:    tenantID,
					Tier:        models.PlanPaid,
					StartedAt:   now,
					ExpiresAt:   expiresAt,
					ActivatedBy: reviewerID,
					UpdatedAt:   now,
				}
				if _, insErr := s.subscriptions.InsertOne(ctx, newSub); insErr == nil {
					return &newSub, nil
				} else if mongo.IsDuplicateKeyError(insErr) {
					return nil, fmt.Errorf("subscription for tenant %s is already active or concurrently modified", tenantID)
				} else {
					return nil, fmt.Errorf("failed to create subscription: %w", insErr)
				}
			}
			return nil, fmt.Errorf("subscription not found or was concurrently modified")
		}
		if mongo.IsDuplicateKeyError(res.Err()) {
			return nil, fmt.Errorf("subscription for tenant %s is already active or concurrently modified", tenantID)
		}
		return nil, fmt.Errorf("failed to activate subscription: %w", res.Err())
	}

	var updated models.Subscription
	if err := res.Decode(&updated); err != nil {
		return nil, fmt.Errorf("failed to decode activated subscription: %w", err)
	}
	return &updated, nil
}

// AdminRevokeSubscription atomically revokes an active subscription with mandatory reason (ADR-0023).
func (s *MongoDB) AdminRevokeSubscription(ctx context.Context, tenantID, subscriptionID, reason, reviewerID string) (*models.Subscription, error) {
	now := time.Now().UTC()
	filter := bson.M{}
	if tenantID != "" {
		filter["tenant_id"] = tenantID
	} else if subscriptionID != "" {
		filter["_id"] = subscriptionID
	} else {
		return nil, fmt.Errorf("tenant_id or subscription_id is required")
	}

	// CAS: only revoke if tier is currently paid or pending_payment
	filter["tier"] = bson.M{"$in": []models.PlanTier{models.PlanPaid, models.PlanPendingPayment}}

	update := bson.M{
		"$set": bson.M{
			"tier":       models.PlanCancelled,
			"reason":     reason,
			"revoked_by": reviewerID,
			"updated_at": now,
		},
	}

	opts := options.FindOneAndUpdate().SetReturnDocument(options.After)
	res := s.subscriptions.FindOneAndUpdate(ctx, filter, update, opts)
	if res.Err() != nil {
		if res.Err() == mongo.ErrNoDocuments {
			return nil, fmt.Errorf("subscription not found, not active, or was concurrently modified")
		}
		return nil, fmt.Errorf("failed to revoke subscription: %w", res.Err())
	}

	var updated models.Subscription
	if err := res.Decode(&updated); err != nil {
		return nil, fmt.Errorf("failed to decode revoked subscription: %w", err)
	}
	return &updated, nil
}

// CreateRating stores a new rating in MongoDB.
func (s *MongoDB) CreateRating(ctx context.Context, r *models.Rating) error {
	_, err := s.ratings.InsertOne(ctx, r)
	return err
}

// GetRatingsForUser returns a page of ratings received by a user.
func (s *MongoDB) GetRatingsForUser(ctx context.Context, userID string, limit, offset int64) ([]*models.Rating, error) {
	if s == nil || s.ratings == nil {
		return []*models.Rating{}, nil
	}
	limit, offset = clampPage(limit, offset, DefaultRatingsPage, MaxRatingsPage)
	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}}).SetLimit(limit).SetSkip(offset)
	cursor, err := s.ratings.Find(ctx, bson.M{"rated_user": userID}, opts)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)

	var ratings []*models.Rating
	if err := cursor.All(ctx, &ratings); err != nil {
		return nil, err
	}
	return ratings, nil
}

// UpdateJobLocation updates the current live location of the employee for a job and appends to waypoints.
func (s *MongoDB) UpdateJobLocation(ctx context.Context, id string, lat, lon float64) error {
	res, err := s.jobs.UpdateOne(ctx, bson.M{"_id": id},
		bson.M{
			"$set": bson.M{
				"current_location": models.Location{Latitude: lat, Longitude: lon},
				"updated_at":       time.Now().UTC(),
			},
			"$push": bson.M{
				"waypoints": models.Location{Latitude: lat, Longitude: lon},
			},
		})
	if err != nil {
		return fmt.Errorf("store: update job location: %w", err)
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("job %q not found", id)
	}
	return nil
}

// CancelJob performs the NON-MONEY side of cancellation: it flips an
// active/pending/awaiting_price_response job to cancelled and stores the
// reason. Escrow-bearing exits are deliberately OUT of scope here — a funded
// job must settle through RefundEscrow (which owns its own guarded
// transition), and reconciliation-flagged jobs must exit through their
// dedicated resolution path. Including those states in this filter previously
// let a direct call strand locked funds permanently (QA audit Q5).
func (s *MongoDB) CancelJob(ctx context.Context, id string, reason string, hist ...models.JobStatusHistoryEntry) error {
	res, err := s.jobs.UpdateOne(ctx,
		bson.M{
			"_id": id,
			"status": bson.M{"$in": []models.JobStatus{
				models.JobStatusActive,
				models.JobStatusPending,
				models.JobStatusPendingDispatch,
				models.JobStatusAwaitingPriceResponse,
			}},
		},
		withHistory(
			bson.M{"$set": bson.M{
				"status":                      models.JobStatusCancelled,
				"sub_status":                  "",
				"current_offered_employee_id": "",
				"offer_expires_at":            nil,
				"cancellation_reason":         reason,
				"updated_at":                  time.Now().UTC(),
			}},
			historyPush(hist...)))
	if err != nil {
		return fmt.Errorf("store: cancel job: %w", err)
	}
	if res.MatchedCount == 0 {
		var job models.Job
		if findErr := s.jobs.FindOne(ctx, bson.M{"_id": id}).Decode(&job); findErr != nil {
			return fmt.Errorf("job %q not found", id)
		}
		return fmt.Errorf("cancel job failed: job %s is not in a cancellable state (currently %s)", id, job.Status)
	}
	return nil
}

// AdminCancelJob cancels a non-terminal job on behalf of support/admin.
// If the job holds locked escrow, it is refunded to the tenant's withdrawable balance.
// Courier locks are released, cancellation requests cleared, and status history stamped.
func (s *MongoDB) AdminCancelJob(ctx context.Context, jobID, reviewerID, reason string) (*models.Job, error) {
	var job models.Job
	if err := s.jobs.FindOne(ctx, bson.M{"_id": jobID}).Decode(&job); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, ErrJobNotFound
		}
		return nil, fmt.Errorf("store: find job %s: %w", jobID, err)
	}

	if job.Status == models.JobStatusCompleted || job.Status == models.JobStatusCancelled {
		return nil, ErrJobAlreadyTerminal
	}

	now := time.Now().UTC()
	histEntry := models.JobStatusHistoryEntry{
		Status:    models.JobStatusCancelled,
		At:        now,
		ActorRole: models.ActorRoleAdmin,
		ActorID:   reviewerID,
		Reason:    reason,
	}

	if job.PaymentMethod != "cod" && job.Status != models.JobStatusPendingDispatch && job.LockedEscrowAmount > 0 {
		if err := s.RefundEscrow(ctx, job.OwnerID, job.ID, job.LockedEscrowAmount, histEntry); err != nil {
			return nil, fmt.Errorf("store: refund escrow for job %s: %w", job.ID, err)
		}
		_ = s.SetCancellationReason(ctx, job.ID, reason)
	} else {
		// Non-escrow cancel: COD, pending_dispatch, or 0 locked escrow
		filter := bson.M{
			"_id": job.ID,
			"status": bson.M{"$in": []models.JobStatus{
				models.JobStatusActive,
				models.JobStatusPending,
				models.JobStatusPendingDispatch,
				models.JobStatusAwaitingPriceResponse,
				models.JobStatusEscrowReconciliationRequired,
			}},
		}
		res, err := s.jobs.UpdateOne(ctx, filter, bson.M{
			"$set": bson.M{
				"status":                      models.JobStatusCancelled,
				"sub_status":                  "",
				"current_offered_employee_id": "",
				"offer_expires_at":            nil,
				"cancellation_reason":         reason,
				"updated_at":                  now,
			},
			"$push": bson.M{
				"status_history": histEntry,
			},
		})
		if err != nil {
			return nil, fmt.Errorf("store: cancel job %s: %w", job.ID, err)
		}
		if res.MatchedCount == 0 {
			return nil, ErrJobStateConflict
		}
	}

	if job.EmployeeID != "" {
		_ = s.ReleaseCourierLock(ctx, job.OwnerID, job.EmployeeID, job.ID)
	}
	if job.CurrentOfferedEmployeeID != "" {
		_ = s.ReleaseCourierLock(ctx, job.OwnerID, job.CurrentOfferedEmployeeID, job.ID)
	}
	_ = s.ClearCancellationRequest(ctx, job.ID)

	job.Status = models.JobStatusCancelled
	job.CancellationReason = reason
	return &job, nil
}

// SetCancellationReason stamps (or restamps) the cancellation reason on a job
// that is ALREADY cancelled — i.e. after a guarded money transition such as
// RefundEscrow flipped it. It can never move a job between states or touch
// escrow fields.
func (s *MongoDB) SetCancellationReason(ctx context.Context, id string, reason string) error {
	res, err := s.jobs.UpdateOne(ctx,
		bson.M{"_id": id, "status": models.JobStatusCancelled},
		bson.M{"$set": bson.M{
			"cancellation_reason": reason,
			"updated_at":          time.Now().UTC(),
		}})
	if err != nil {
		return fmt.Errorf("store: set cancellation reason: %w", err)
	}
	if res.MatchedCount == 0 {
		var job models.Job
		if findErr := s.jobs.FindOne(ctx, bson.M{"_id": id}).Decode(&job); findErr != nil {
			return fmt.Errorf("job %q not found", id)
		}
		return fmt.Errorf("cancellation reason refused: job %s is not cancelled (currently %s)", id, job.Status)
	}
	return nil
}

// RefundEscrow returns locked escrow back to WithdrawableBalance.
func (s *MongoDB) RefundEscrow(ctx context.Context, tenantID, jobID string, amount float64, hist ...models.JobStatusHistoryEntry) error {
	if err := checkAmount(amount); err != nil {
		return err
	}
	w, err := s.GetOrCreateWallet(ctx, tenantID)
	if err != nil {
		return err
	}
	if w.EscrowBalance < amount {
		return fmt.Errorf("insufficient escrow balance to refund: have %.2f, need %.2f", w.EscrowBalance, amount)
	}

	// The cancellation history entry rides the job-status update of the
	// refund; wallet/ledger steps are untouched (ADR-0028 §2.3).
	var push bson.M
	if len(hist) > 0 && hist[0].Status != "" {
		push = historyPush(hist...)
	}

	runTx := func(sc context.Context, isFallback bool) error {
		// Capture the job's prior state so a compensating revert can restore
		// it if a later step fails. The revert closures are no-ops inside a
		// real multi-document transaction (abort handles it); they only act
		// in the non-transactional fallback where each step commits
		// immediately and a mid-sequence failure would otherwise strand
		// mutated state — mirroring ReleaseEscrowWithSplit.
		prevJobStatus := models.JobStatusCancelled
		var prev models.Job
		if err := s.jobs.FindOne(sc, bson.M{"_id": jobID}).Decode(&prev); err == nil && prev.Status != "" {
			prevJobStatus = prev.Status
		}

		revertJob := func() {
			if isFallback {
				_, _ = s.jobs.UpdateOne(sc, bson.M{"_id": jobID}, bson.M{
					"$inc": bson.M{"locked_escrow_amount": amount},
					"$set": bson.M{"status": prevJobStatus, "updated_at": time.Now().UTC()},
				})
			}
		}

		// Atomic check and deduct against that job's own locked amount by updating the job document.
		// status must be Active or Pending, and locked_escrow_amount >= amount.
		resJob, err := s.jobs.UpdateOne(sc,
			bson.M{
				"_id":                  jobID,
				"status":               bson.M{"$in": []models.JobStatus{models.JobStatusActive, models.JobStatusPending, models.JobStatusEscrowReconciliationRequired}},
				"locked_escrow_amount": bson.M{"$gte": amount},
			},
			withHistory(
				bson.M{
					"$inc": bson.M{"locked_escrow_amount": -amount},
					"$set": bson.M{"status": models.JobStatusCancelled, "sub_status": "", "updated_at": time.Now().UTC()},
				}, push))
		if err != nil {
			return fmt.Errorf("failed to update job escrow/status: %w", err)
		}
		if resJob.MatchedCount == 0 {
			return fmt.Errorf("escrow refund failed: job %s is not active/pending or has insufficient locked escrow", jobID)
		}

		opts := options.FindOneAndUpdate().SetReturnDocument(options.After)
		var updatedWallet models.Wallet
		err = s.wallets.FindOneAndUpdate(sc,
			bson.M{"tenant_id": tenantID, "escrow_balance": bson.M{"$gte": amount}},
			bson.M{
				"$inc": bson.M{"escrow_balance": -amount, "withdrawable_balance": amount},
				"$set": bson.M{"updated_at": time.Now().UTC()},
			},
			opts,
		).Decode(&updatedWallet)
		if err != nil {
			revertJob()
			if errors.Is(err, mongo.ErrNoDocuments) {
				return fmt.Errorf("escrow refund failed: insufficient escrow balance")
			}
			return err
		}
		balAfter := updatedWallet.WithdrawableBalance
		balBefore := balAfter - amount

		revertWalletAndJob := func() {
			if isFallback {
				_, _ = s.wallets.UpdateOne(sc, bson.M{"tenant_id": tenantID}, bson.M{
					"$inc": bson.M{"escrow_balance": amount, "withdrawable_balance": -amount},
					"$set": bson.M{"updated_at": time.Now().UTC()},
				})
				revertJob()
			}
		}

		_, err = s.ledger.InsertOne(sc, models.TransactionLedger{
			ID: newRecordID("tx", "-refund"), TenantID: tenantID, JobID: jobID,
			Type: models.TxEscrowRelease, Amount: amount,
			BalanceBefore: balBefore, BalanceAfter: balAfter,
			Description: fmt.Sprintf("escrow refund for cancelled job %s", jobID), Timestamp: time.Now().UTC(),
		})
		if err != nil {
			revertWalletAndJob()
			return err
		}
		return nil
	}

	session, err := s.client.StartSession()
	if err != nil {
		return runTx(ctx, true)
	}
	defer session.EndSession(ctx)

	err = mongo.WithSession(ctx, session, func(sc context.Context) error {
		if err := session.StartTransaction(); err != nil {
			return err
		}
		if err := runTx(sc, false); err != nil {
			_ = session.AbortTransaction(sc)
			return err
		}
		return session.CommitTransaction(sc)
	})

	if err != nil && (strings.Contains(err.Error(), "Transaction numbers") || strings.Contains(err.Error(), "replica set")) {
		logsafe.Printf("[USER-STORE] Standalone MongoDB detected. Falling back to sequential execution for RefundEscrow.")
		return runTx(ctx, true)
	}
	return err
}

func (s *MongoDB) RollbackEscrow(ctx context.Context, tenantID string, amount float64) error {
	if err := checkAmount(amount); err != nil {
		return err
	}
	if _, err := s.GetOrCreateWallet(ctx, tenantID); err != nil {
		return err
	}
	opts := options.FindOneAndUpdate().SetReturnDocument(options.After)
	var updated models.Wallet
	err := s.wallets.FindOneAndUpdate(ctx,
		bson.M{"tenant_id": tenantID, "escrow_balance": bson.M{"$gte": amount}},
		bson.M{
			"$inc": bson.M{"escrow_balance": -amount, "withdrawable_balance": amount},
			"$set": bson.M{"updated_at": time.Now().UTC()},
		},
		opts,
	).Decode(&updated)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return fmt.Errorf("escrow rollback failed: insufficient escrow balance")
		}
		return err
	}
	balAfter := updated.WithdrawableBalance
	balBefore := balAfter - amount
	_, err = s.ledger.InsertOne(ctx, models.TransactionLedger{
		ID: newRecordID("tx", "-rollback"), TenantID: tenantID,
		Type: models.TxEscrowRelease, Amount: amount,
		BalanceBefore: balBefore, BalanceAfter: balAfter,
		Description: "escrow lock rollback due to persistence failure", Timestamp: time.Now().UTC(),
	})
	return err
}

func (s *MongoDB) DeleteJob(ctx context.Context, id string) error {
	_, err := s.jobs.DeleteOne(ctx, bson.M{"_id": id})
	return err
}

func (s *MongoDB) CountJobsByOwner(ctx context.Context, ownerID string) (int, error) {
	count, err := s.jobs.CountDocuments(ctx, bson.M{"owner_id": ownerID})
	return int(count), err
}

// GetReconciliationQueueByOwner returns all jobs for an owner currently in status escrow_reconciliation_required.
func (s *MongoDB) GetReconciliationQueueByOwner(ctx context.Context, ownerID string) ([]*models.Job, error) {
	var jobs []*models.Job
	filter := bson.M{
		"owner_id": ownerID,
		"status":   models.JobStatusEscrowReconciliationRequired,
	}
	opts := options.Find().SetSort(bson.D{{Key: "updated_at", Value: -1}}).SetLimit(100)
	cursor, err := s.jobs.Find(ctx, filter, opts)
	if err != nil {
		return nil, fmt.Errorf("store: get reconciliation queue by owner: %w", err)
	}
	defer cursor.Close(ctx)
	if err := cursor.All(ctx, &jobs); err != nil {
		return nil, fmt.Errorf("store: decode reconciliation queue by owner: %w", err)
	}
	if jobs == nil {
		jobs = make([]*models.Job, 0)
	}
	return jobs, nil
}

// RejectPayoutRequest flips a payout request from "requested" to "rejected"
// (CAS-guarded so an approved/paid/rejected request can never be mutated),
// restores the previously deducted funds to the owner's withdrawable and
// total balances, and records a payout_refund ledger entry. This is the
// store capability backing the admin rejection flow, which remains deferred
// to the Support Agent Console per ADR-0018.
func (s *MongoDB) RejectPayoutRequest(ctx context.Context, payoutID, reason string) error {
	now := time.Now().UTC()

	// CAS: only a request still in "requested" state can be rejected.
	res := s.payoutRequests.FindOneAndUpdate(ctx,
		bson.M{"_id": payoutID, "status": models.PayoutStatusRequested},
		bson.M{"$set": bson.M{
			"status":           models.PayoutStatusRejected,
			"rejection_reason": reason,
			"updated_at":       now,
		}},
	)
	if res.Err() != nil {
		if res.Err() == mongo.ErrNoDocuments {
			return fmt.Errorf("payout request %s not found or not in requested state", payoutID)
		}
		return fmt.Errorf("failed to reject payout request: %w", res.Err())
	}

	var pr models.PayoutRequest
	if err := res.Decode(&pr); err != nil {
		return fmt.Errorf("failed to decode rejected payout request: %w", err)
	}

	// compensateStatusFlip returns the request to "requested" when a later
	// step fails, so the rejection can be retried instead of silently
	// consuming the CAS slot and stranding the owner's deducted funds.
	compensateStatusFlip := func(cause error) error {
		back := s.payoutRequests.FindOneAndUpdate(ctx,
			bson.M{"_id": payoutID, "status": models.PayoutStatusRejected},
			bson.M{
				"$set":   bson.M{"status": models.PayoutStatusRequested, "updated_at": time.Now().UTC()},
				"$unset": bson.M{"rejection_reason": ""},
			},
		)
		if back.Err() != nil {
			logsafe.Printf("[USER-STORE] CRITICAL: failed to revert rejected-payout status flip for %s after restore failure (%v): %v — payout may be stranded in 'rejected'", payoutID, cause, back.Err())
		}
		return cause
	}

	// Restore the deducted funds. On any failure the status flip above is
	// compensated so the rejection stays retryable (QA audit finding Q2:
	// the previous code consumed the CAS first and returned on restore
	// failure, permanently stranding the deducted amount).
	wres, err := s.wallets.UpdateOne(ctx,
		bson.M{"tenant_id": pr.TenantID},
		bson.M{
			"$inc": bson.M{"withdrawable_balance": pr.Amount, "total_balance": pr.Amount},
			"$set": bson.M{"updated_at": now},
		})
	if err != nil {
		return compensateStatusFlip(fmt.Errorf("failed to restore wallet balance for rejected payout: %w", err))
	}
	if wres.MatchedCount == 0 {
		return compensateStatusFlip(fmt.Errorf("wallet for tenant %s not found while restoring rejected payout", pr.TenantID))
	}

	if _, err := s.ledger.InsertOne(ctx, models.TransactionLedger{
		ID: newRecordID("tx", ""), TenantID: pr.TenantID,
		Type: models.TxPayoutRefund, Amount: pr.Amount,
		Description: fmt.Sprintf("payout %s rejected: %s", payoutID, reason),
		Timestamp:   now,
	}); err != nil {
		logsafe.Printf("[ERROR] failed to insert payout_refund ledger entry: %v", err)
	}

	return nil
}

// AdminListPayoutRequests returns payout requests across all tenants with optional status filter and pagination.
func (s *MongoDB) AdminListPayoutRequests(ctx context.Context, status string, page, limit int64) ([]*models.PayoutRequest, int64, error) {
	filter := bson.M{}
	if status != "" {
		filter["status"] = status
	}

	total, err := s.payoutRequests.CountDocuments(ctx, filter)
	if err != nil {
		return nil, 0, fmt.Errorf("store: count payout requests: %w", err)
	}

	if limit <= 0 || limit > 100 {
		limit = 20
	}
	if page < 1 {
		page = 1
	}
	skip := (page - 1) * limit

	opts := options.Find().
		SetSort(bson.D{{Key: "created_at", Value: -1}}).
		SetSkip(skip).
		SetLimit(limit)

	cursor, err := s.payoutRequests.Find(ctx, filter, opts)
	if err != nil {
		return nil, 0, fmt.Errorf("store: find payout requests: %w", err)
	}
	defer cursor.Close(ctx)

	var reqs []*models.PayoutRequest
	if err := cursor.All(ctx, &reqs); err != nil {
		return nil, 0, fmt.Errorf("store: decode payout requests: %w", err)
	}
	if reqs == nil {
		reqs = make([]*models.PayoutRequest, 0)
	}
	return reqs, total, nil
}

// UpsertEmployeeLocation writes or updates the latest reported location for an employee in a tenant.
func (s *MongoDB) UpsertEmployeeLocation(ctx context.Context, loc *models.EmployeeLocation) error {
	filter := bson.M{
		"tenant_id":   loc.TenantID,
		"employee_id": loc.EmployeeID,
	}
	update := bson.M{
		"$set": bson.M{
			"latitude":   loc.Latitude,
			"longitude":  loc.Longitude,
			"updated_at": loc.UpdatedAt,
		},
	}
	opts := options.UpdateOne().SetUpsert(true)
	_, err := s.employeeLocations.UpdateOne(ctx, filter, update, opts)
	return err
}

// GetEmployeeLocation fetches the most recently reported location for a specific employee.
func (s *MongoDB) GetEmployeeLocation(ctx context.Context, tenantID, employeeID string) (*models.EmployeeLocation, error) {
	filter := bson.M{
		"tenant_id":   tenantID,
		"employee_id": employeeID,
	}
	var loc models.EmployeeLocation
	err := s.employeeLocations.FindOne(ctx, filter).Decode(&loc)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, nil
		}
		return nil, err
	}
	return &loc, nil
}

// GetFreshEmployeeLocations fetches all employee location records for a tenant updated within maxAge.
func (s *MongoDB) GetFreshEmployeeLocations(ctx context.Context, tenantID string, maxAge time.Duration) ([]models.EmployeeLocation, error) {
	threshold := time.Now().UTC().Add(-maxAge)
	filter := bson.M{
		"tenant_id":  tenantID,
		"updated_at": bson.M{"$gte": threshold},
	}
	cursor, err := s.employeeLocations.Find(ctx, filter)
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)

	var locs []models.EmployeeLocation
	if err := cursor.All(ctx, &locs); err != nil {
		return nil, err
	}
	return locs, nil
}

// TryAcquireCourierLock attempts to atomically lock a courier to a specific job.
// It succeeds only if active_job_id is unset, empty, or already matches the given jobID.
// If an active_job_id is held by an old job that is already completed or cancelled, it self-heals.
func (s *MongoDB) TryAcquireCourierLock(ctx context.Context, tenantID, employeeID, jobID string) (bool, error) {
	filter := bson.M{
		"tenant_id":   tenantID,
		"employee_id": employeeID,
		"$or": []bson.M{
			{"active_job_id": bson.M{"$exists": false}},
			{"active_job_id": ""},
			{"active_job_id": nil},
			{"active_job_id": jobID},
		},
	}
	update := bson.M{
		"$set": bson.M{
			"active_job_id": jobID,
		},
	}
	res, err := s.employeeLocations.UpdateOne(ctx, filter, update)
	if err != nil {
		return false, fmt.Errorf("store: acquire courier lock: %w", err)
	}
	if res.MatchedCount > 0 {
		return true, nil
	}

	// Self-healing: check if the holding job has already terminated (completed/cancelled)
	empLoc, err := s.GetEmployeeLocation(ctx, tenantID, employeeID)
	if err == nil && empLoc != nil && empLoc.ActiveJobID != "" && empLoc.ActiveJobID != jobID {
		oldJob := s.GetJob(ctx, empLoc.ActiveJobID)
		if oldJob == nil || oldJob.Status == models.JobStatusCompleted || oldJob.Status == models.JobStatusCancelled || oldJob.Status == models.JobStatusUnavailable {
			// Clear stale lock and retry once. A store error here is returned
			// rather than reported as "courier busy" (BE-ERR).
			if err := s.ReleaseCourierLock(ctx, tenantID, employeeID, empLoc.ActiveJobID); err != nil {
				return false, fmt.Errorf("store: release stale courier lock: %w", err)
			}
			resRetry, errRetry := s.employeeLocations.UpdateOne(ctx, filter, update)
			if errRetry != nil {
				return false, fmt.Errorf("store: acquire courier lock (retry): %w", errRetry)
			}
			if resRetry.MatchedCount > 0 {
				return true, nil
			}
		}
	}

	return false, nil
}

// ReleaseCourierLock clears active_job_id if it currently matches jobID.
func (s *MongoDB) ReleaseCourierLock(ctx context.Context, tenantID, employeeID, jobID string) error {
	filter := bson.M{
		"tenant_id":     tenantID,
		"employee_id":   employeeID,
		"active_job_id": jobID,
	}
	update := bson.M{
		"$set": bson.M{
			"active_job_id": "",
		},
	}
	_, err := s.employeeLocations.UpdateOne(ctx, filter, update)
	return err
}

// GetGlobalReconciliationQueue returns all jobs in status escrow_reconciliation_required across all tenants (ADR-0023).
func (s *MongoDB) GetGlobalReconciliationQueue(ctx context.Context, page, limit int64) ([]*models.Job, int64, error) {
	filter := bson.M{
		"status": models.JobStatusEscrowReconciliationRequired,
	}

	total, err := s.jobs.CountDocuments(ctx, filter)
	if err != nil {
		return nil, 0, fmt.Errorf("store: count global reconciliation queue: %w", err)
	}

	if limit <= 0 || limit > 100 {
		limit = 20
	}
	if page < 1 {
		page = 1
	}
	skip := (page - 1) * limit

	opts := options.Find().
		SetSort(bson.D{{Key: "updated_at", Value: -1}, {Key: "created_at", Value: -1}}).
		SetSkip(skip).
		SetLimit(limit)

	cursor, err := s.jobs.Find(ctx, filter, opts)
	if err != nil {
		return nil, 0, fmt.Errorf("store: find global reconciliation queue: %w", err)
	}
	defer cursor.Close(ctx)

	var jobs []*models.Job
	if err := cursor.All(ctx, &jobs); err != nil {
		return nil, 0, fmt.Errorf("store: decode global reconciliation queue: %w", err)
	}
	if jobs == nil {
		jobs = make([]*models.Job, 0)
	}
	return jobs, total, nil
}

// AdminResolveReconciliation applies a CAS-guarded resolution on a disputed job in status escrow_reconciliation_required (ADR-0023).
func (s *MongoDB) AdminResolveReconciliation(ctx context.Context, jobID, decision, reason, reviewerID string) (*models.Job, error) {
	job := s.GetJob(ctx, jobID)
	if job == nil {
		return nil, fmt.Errorf("job %s not found", jobID)
	}

	if job.Status != models.JobStatusEscrowReconciliationRequired {
		return nil, fmt.Errorf("job %s is no longer pending reconciliation or was concurrently modified", jobID)
	}

	amount := job.LockedEscrowAmount

	switch decision {
	case "release_to_employee":
		// The completion entry rides the same CAS update as the status flip
		// (ADR-0028 §2.3); admin resolutions are always reviewer-attributed.
		releaseEntry := models.JobStatusHistoryEntry{
			Status:    models.JobStatusCompleted,
			At:        time.Now().UTC(),
			ActorRole: models.ActorRoleAdmin,
			ActorID:   reviewerID,
			Reason:    fmt.Sprintf("reconciliation resolved: release_to_employee (%s)", reason),
		}

		note := fmt.Sprintf("admin_reconciliation_resolved: release_to_employee by reviewer %s - reason: %s", reviewerID, reason)

		if job.PaymentMethod == "cod" {
			// CAS transition for COD job
			res := s.jobs.FindOneAndUpdate(ctx,
				bson.M{"_id": jobID, "status": models.JobStatusEscrowReconciliationRequired},
				withHistory(
					bson.M{"$set": bson.M{
						"status":              models.JobStatusCompleted,
						"reconciliation_note": note,
						"updated_at":          time.Now().UTC(),
					}},
					historyPush(releaseEntry)),
				options.FindOneAndUpdate().SetReturnDocument(options.After),
			)
			if res.Err() != nil {
				if res.Err() == mongo.ErrNoDocuments {
					return nil, fmt.Errorf("job %s is no longer pending reconciliation or was concurrently modified", jobID)
				}
				return nil, fmt.Errorf("failed to update job status for reconciliation release: %w", res.Err())
			}
			var updatedJob models.Job
			if err := res.Decode(&updatedJob); err != nil {
				return nil, fmt.Errorf("failed to decode updated job: %w", err)
			}
			return &updatedJob, nil
		}

		if amount > 0 {
			// ReleaseEscrowWithSplit executes the atomic CAS on job status (EscrowReconciliationRequired -> Completed)
			// and releases 100% escrow to the tenant wallet.
			if err := s.ReleaseEscrowWithSplit(ctx, job.OwnerID, job.ID, amount, releaseEntry); err != nil {
				if strings.Contains(err.Error(), "not active") || strings.Contains(err.Error(), "insufficient") {
					return nil, fmt.Errorf("job %s is no longer pending reconciliation or was concurrently modified", jobID)
				}
				return nil, fmt.Errorf("escrow release failed: %w", err)
			}
		}

		// Update note with reviewer details. With escrow already released the
		// note update is a no-op on status; with zero locked escrow this call
		// IS the recon->completed transition and must carry the entry.
		var noteEntry []models.JobStatusHistoryEntry
		if amount == 0 {
			noteEntry = []models.JobStatusHistoryEntry{releaseEntry}
		}
		if err := s.UpdateJobReconciliation(ctx, job.ID, models.JobStatusCompleted, note, "", amount, noteEntry...); err != nil {
			logsafe.Printf("[ERROR] failed to update reconciliation note for job %s: %v", job.ID, err)
		}

		updatedJob := s.GetJob(ctx, job.ID)
		if updatedJob == nil {
			return nil, fmt.Errorf("job %s not found after resolution", jobID)
		}
		return updatedJob, nil

	case "refund_to_customer":
		// Symmetric to the release case: the cancellation entry rides the
		// same CAS update as the status flip.
		refundEntry := models.JobStatusHistoryEntry{
			Status:    models.JobStatusCancelled,
			At:        time.Now().UTC(),
			ActorRole: models.ActorRoleAdmin,
			ActorID:   reviewerID,
			Reason:    fmt.Sprintf("reconciliation resolved: refund_to_customer (%s)", reason),
		}

		note := fmt.Sprintf("admin_reconciliation_resolved: refund_to_customer by reviewer %s - reason: %s", reviewerID, reason)

		if job.PaymentMethod == "cod" {
			// CAS transition for COD job refund/cancellation
			res := s.jobs.FindOneAndUpdate(ctx,
				bson.M{"_id": jobID, "status": models.JobStatusEscrowReconciliationRequired},
				withHistory(
					bson.M{"$set": bson.M{
						"status":              models.JobStatusCancelled,
						"reconciliation_note": note,
						"updated_at":          time.Now().UTC(),
					}},
					historyPush(refundEntry)),
				options.FindOneAndUpdate().SetReturnDocument(options.After),
			)
			if res.Err() != nil {
				if res.Err() == mongo.ErrNoDocuments {
					return nil, fmt.Errorf("job %s is no longer pending reconciliation or was concurrently modified", jobID)
				}
				return nil, fmt.Errorf("failed to update job status for reconciliation refund: %w", res.Err())
			}
			var updatedJob models.Job
			if err := res.Decode(&updatedJob); err != nil {
				return nil, fmt.Errorf("failed to decode updated job: %w", err)
			}
			return &updatedJob, nil
		}

		if amount > 0 {
			// RefundEscrow executes the atomic CAS on job status (EscrowReconciliationRequired -> Cancelled)
			// and restores escrow to the tenant wallet.
			if err := s.RefundEscrow(ctx, job.OwnerID, job.ID, amount, refundEntry); err != nil {
				if strings.Contains(err.Error(), "not active") || strings.Contains(err.Error(), "insufficient") {
					return nil, fmt.Errorf("job %s is no longer pending reconciliation or was concurrently modified", jobID)
				}
				return nil, fmt.Errorf("escrow refund failed: %w", err)
			}
		}

		// Update note with reviewer details; carries the entry only when the
		// zero-escrow path is the actual recon->cancelled transition.
		var noteEntry []models.JobStatusHistoryEntry
		if amount == 0 {
			noteEntry = []models.JobStatusHistoryEntry{refundEntry}
		}
		if err := s.UpdateJobReconciliation(ctx, job.ID, models.JobStatusCancelled, note, "", 0, noteEntry...); err != nil {
			logsafe.Printf("[ERROR] failed to update reconciliation note for job %s: %v", job.ID, err)
		}

		updatedJob := s.GetJob(ctx, job.ID)
		if updatedJob == nil {
			return nil, fmt.Errorf("job %s not found after resolution", jobID)
		}
		return updatedJob, nil

	default:
		return nil, fmt.Errorf("invalid decision: %s", decision)
	}
}

// GetOverviewStats returns counts for pending subscriptions, GPS disputes (escrow_reconciliation_required),
// stuck COD jobs, and jobs today grouped by status.
func (s *MongoDB) GetOverviewStats(ctx context.Context) (pendingSubs int64, gpsDisputes int64, stuckCODJobs int64, jobsToday map[string]int, err error) {
	pendingSubs, err = s.subscriptions.CountDocuments(ctx, bson.M{"tier": "pending_payment"})
	if err != nil {
		return 0, 0, 0, nil, fmt.Errorf("failed to count pending subscriptions: %w", err)
	}

	gpsDisputes, err = s.jobs.CountDocuments(ctx, bson.M{"status": models.JobStatusEscrowReconciliationRequired})
	if err != nil {
		return 0, 0, 0, nil, fmt.Errorf("failed to count gps disputes: %w", err)
	}

	stuckReport, err := CountStuckCODReconciliationJobs(ctx, s.db)
	if err != nil {
		return 0, 0, 0, nil, fmt.Errorf("failed to count stuck cod jobs: %w", err)
	}
	stuckCODJobs = stuckReport.Total

	now := time.Now().UTC()
	startOfToday := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	jobsToday = make(map[string]int)

	knownStatuses := []string{
		string(models.JobStatusPending),
		string(models.JobStatusPendingDispatch),
		string(models.JobStatusUnavailable),
		string(models.JobStatusAwaitingPriceResponse),
		string(models.JobStatusActive),
		string(models.JobStatusCompleted),
		string(models.JobStatusCancelled),
		string(models.JobStatusEscrowReconciliationRequired),
	}
	for _, st := range knownStatuses {
		jobsToday[st] = 0
	}

	cursor, err := s.jobs.Aggregate(ctx, mongo.Pipeline{
		{{Key: "$match", Value: bson.M{"created_at": bson.M{"$gte": startOfToday}}}},
		{{Key: "$group", Value: bson.M{
			"_id":   "$status",
			"count": bson.M{"$sum": 1},
		}}},
	})
	if err != nil {
		return 0, 0, 0, nil, fmt.Errorf("failed to aggregate jobs today: %w", err)
	}
	defer cursor.Close(ctx)

	type statusGroup struct {
		Status string `bson:"_id"`
		Count  int    `bson:"count"`
	}
	for cursor.Next(ctx) {
		var g statusGroup
		if err := cursor.Decode(&g); err == nil && g.Status != "" {
			jobsToday[g.Status] = g.Count
		}
	}

	return pendingSubs, gpsDisputes, stuckCODJobs, jobsToday, nil
}

// GetRatingsForJob returns all ratings submitted for a job.
func (s *MongoDB) GetRatingsForJob(ctx context.Context, jobID string) ([]*models.Rating, error) {
	if s == nil || s.ratings == nil || jobID == "" {
		return []*models.Rating{}, nil
	}
	cursor, err := s.ratings.Find(ctx, bson.M{"job_id": jobID})
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)

	var ratings []*models.Rating
	if err := cursor.All(ctx, &ratings); err != nil {
		return nil, err
	}
	if ratings == nil {
		ratings = []*models.Rating{}
	}
	return ratings, nil
}

// AdminJobFilter holds filtering criteria for reviewer jobs search.
type AdminJobFilter struct {
	JobID                   string
	CustomerID              string
	OwnerID                 string
	CourierID               string
	Phone                   string
	ResolvedUserIDsForPhone []string
	Status                  string
	DateFrom                *time.Time
	DateTo                  *time.Time
}

// AdminListJobs returns a paginated list of jobs matching the filters, plus total count.
func (s *MongoDB) AdminListJobs(ctx context.Context, f AdminJobFilter, page, limit int64) ([]*models.Job, int64, error) {
	if page < 1 {
		page = 1
	}
	if limit < 1 || limit > 100 {
		limit = 20
	}
	skip := (page - 1) * limit

	var andClauses []bson.M

	if f.JobID != "" {
		andClauses = append(andClauses, bson.M{"_id": f.JobID})
	}
	if f.CustomerID != "" {
		andClauses = append(andClauses, bson.M{"user_id": f.CustomerID})
	}
	if f.OwnerID != "" {
		andClauses = append(andClauses, bson.M{"owner_id": f.OwnerID})
	}
	if f.CourierID != "" {
		andClauses = append(andClauses, bson.M{"employee_id": f.CourierID})
	}
	if f.Status != "" {
		andClauses = append(andClauses, bson.M{"$or": []bson.M{
			{"status": f.Status},
			{"sub_status": f.Status},
		}})
	}
	if f.Phone != "" {
		phoneClauses := []bson.M{
			{"recipient.phone": f.Phone},
		}
		for _, uid := range f.ResolvedUserIDsForPhone {
			phoneClauses = append(phoneClauses, bson.M{"user_id": uid})
			phoneClauses = append(phoneClauses, bson.M{"employee_id": uid})
		}
		andClauses = append(andClauses, bson.M{"$or": phoneClauses})
	}
	if f.DateFrom != nil || f.DateTo != nil {
		dateFilter := bson.M{}
		if f.DateFrom != nil {
			dateFilter["$gte"] = *f.DateFrom
		}
		if f.DateTo != nil {
			dateFilter["$lte"] = *f.DateTo
		}
		andClauses = append(andClauses, bson.M{"created_at": dateFilter})
	}

	filter := bson.M{}
	if len(andClauses) == 1 {
		filter = andClauses[0]
	} else if len(andClauses) > 1 {
		filter = bson.M{"$and": andClauses}
	}

	total, err := s.jobs.CountDocuments(ctx, filter)
	if err != nil {
		return nil, 0, fmt.Errorf("store: admin count jobs: %w", err)
	}

	opts := options.Find().
		SetSort(bson.D{{Key: "created_at", Value: -1}}).
		SetSkip(skip).
		SetLimit(limit)

	cursor, err := s.jobs.Find(ctx, filter, opts)
	if err != nil {
		return nil, 0, fmt.Errorf("store: admin query jobs: %w", err)
	}
	defer cursor.Close(ctx)

	var jobs []*models.Job
	if err := cursor.All(ctx, &jobs); err != nil {
		return nil, 0, fmt.Errorf("store: admin decode jobs: %w", err)
	}
	if jobs == nil {
		jobs = []*models.Job{}
	}
	return jobs, total, nil
}
