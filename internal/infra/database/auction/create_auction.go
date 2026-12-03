package auction

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"fullcycle-auction_go/configuration/logger"
	"fullcycle-auction_go/internal/entity/auction_entity"
	"fullcycle-auction_go/internal/internal_error"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

const (
	envAuctionDuration     = "AUCTION_DURATION"
	envAuctionInterval     = "AUCTION_INTERVAL"
	defaultAuctionDuration = 5 * time.Minute
	auctionCloseTimeout    = 10 * time.Second
)

type AuctionEntityMongo struct {
	Id          string                          `bson:"_id"`
	ProductName string                          `bson:"product_name"`
	Category    string                          `bson:"category"`
	Description string                          `bson:"description"`
	Condition   auction_entity.ProductCondition `bson:"condition"`
	Status      auction_entity.AuctionStatus    `bson:"status"`
	Timestamp   int64                           `bson:"timestamp"`
}
type AuctionRepository struct {
	Collection *mongo.Collection
	// afterClose is notified when the background closer finishes.
	// Production leaves it nil. Tests use it to wait without racing the driver.
	afterClose func(auctionID string)
}

func NewAuctionRepository(database *mongo.Database) *AuctionRepository {
	return &AuctionRepository{
		Collection: database.Collection("auctions"),
	}
}

// GetAuctionDuration resolves how long an auction stays open.
// AUCTION_DURATION wins when it is a positive time.ParseDuration value,
// then AUCTION_INTERVAL (the variable already used by bid validation),
// then 5 minutes — the same default the bid repository used originally.
func GetAuctionDuration() time.Duration {
	if duration, ok := durationFromEnv(envAuctionDuration); ok {
		return duration
	}
	if duration, ok := durationFromEnv(envAuctionInterval); ok {
		return duration
	}
	return defaultAuctionDuration
}

func durationFromEnv(key string) (time.Duration, bool) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return 0, false
	}

	duration, err := time.ParseDuration(raw)
	if err != nil || duration <= 0 {
		logger.Error(
			fmt.Sprintf("invalid %s=%q, ignoring", key, raw),
			fmt.Errorf("auction duration must be a positive time.ParseDuration value"),
		)
		return 0, false
	}

	return duration, true
}

func (ar *AuctionRepository) CreateAuction(
	ctx context.Context,
	auctionEntity *auction_entity.Auction) *internal_error.InternalError {
	auctionEntityMongo := &AuctionEntityMongo{
		Id:          auctionEntity.Id,
		ProductName: auctionEntity.ProductName,
		Category:    auctionEntity.Category,
		Description: auctionEntity.Description,
		Condition:   auctionEntity.Condition,
		Status:      auctionEntity.Status,
		Timestamp:   auctionEntity.Timestamp.Unix(),
	}
	_, err := ar.Collection.InsertOne(ctx, auctionEntityMongo)
	if err != nil {
		logger.Error("Error trying to insert auction", err)
		return internal_error.NewInternalServerError("Error trying to insert auction")
	}

	// The handler returns — and cancels the request context — as soon as the
	// insert is acknowledged. Closing the auction has to outlive that request,
	// so the goroutine keeps only a copy of the id and uses its own context
	// later. *mongo.Collection is safe for concurrent use; nothing else on the
	// repository is shared with the goroutine, so no extra lock is required.
	auctionID := auctionEntity.Id
	duration := GetAuctionDuration()
	go ar.closeAuctionAfter(auctionID, duration)

	return nil
}

func (ar *AuctionRepository) closeAuctionAfter(auctionID string, duration time.Duration) {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	defer ar.notifyClosed(auctionID)

	select {
	case <-timer.C:
		ar.completeAuction(auctionID)
	}
}

func (ar *AuctionRepository) notifyClosed(auctionID string) {
	if ar.afterClose != nil {
		ar.afterClose(auctionID)
	}
}

func (ar *AuctionRepository) completeAuction(auctionID string) {
	ctx, cancel := context.WithTimeout(context.Background(), auctionCloseTimeout)
	defer cancel()

	filter := bson.M{"_id": auctionID}
	update := bson.M{"$set": bson.M{"status": auction_entity.Completed}}

	result, err := ar.Collection.UpdateOne(ctx, filter, update)
	if err != nil {
		logger.Error(fmt.Sprintf("Error trying to close auction id=%s", auctionID), err)
		return
	}
	if result == nil || result.MatchedCount == 0 {
		logger.Error(
			fmt.Sprintf("Auction id=%s was not updated to completed", auctionID),
			fmt.Errorf("no auction document matched the close filter"),
		)
		return
	}

	logger.Info(fmt.Sprintf("Auction id=%s closed automatically", auctionID))
}
