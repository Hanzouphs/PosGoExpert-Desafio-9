package mongodb

import (
	"context"
	"fmt"
	"os"
	"time"

	"fullcycle-auction_go/configuration/logger"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	MONGODB_URL = "MONGODB_URL"
	MONGODB_DB  = "MONGODB_DB"
)

func NewMongoDBConnection(ctx context.Context) (*mongo.Database, error) {
	mongoURL := os.Getenv(MONGODB_URL)
	mongoDatabase := os.Getenv(MONGODB_DB)

	clientOpts := options.Client().ApplyURI(mongoURL)

	const attempts = 15
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		client, err := mongo.Connect(ctx, clientOpts)
		if err != nil {
			lastErr = err
		} else {
			pingCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			lastErr = client.Ping(pingCtx, nil)
			cancel()
			if lastErr == nil {
				return client.Database(mongoDatabase), nil
			}
			_ = client.Disconnect(context.Background())
		}

		logger.Error(
			fmt.Sprintf("Error trying to connect to mongodb database (attempt %d/%d)", attempt, attempts),
			lastErr,
		)
		if attempt == attempts {
			break
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}

	return nil, lastErr
}
