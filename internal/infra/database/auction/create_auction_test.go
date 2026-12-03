package auction

import (
	"context"
	"os"
	"testing"
	"time"

	"fullcycle-auction_go/internal/entity/auction_entity"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/event"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type startedCommand struct {
	name    string
	command bson.Raw
}

func TestGetAuctionDuration(t *testing.T) {
	t.Run("prefers AUCTION_DURATION over AUCTION_INTERVAL", func(t *testing.T) {
		t.Setenv(envAuctionDuration, "250ms")
		t.Setenv(envAuctionInterval, "9s")

		if got := GetAuctionDuration(); got != 250*time.Millisecond {
			t.Fatalf("GetAuctionDuration() = %s, want 250ms", got)
		}
	})

	t.Run("falls back to AUCTION_INTERVAL", func(t *testing.T) {
		t.Setenv(envAuctionDuration, "")
		t.Setenv(envAuctionInterval, "1500ms")

		if got := GetAuctionDuration(); got != 1500*time.Millisecond {
			t.Fatalf("GetAuctionDuration() = %s, want 1.5s", got)
		}
	})

	t.Run("ignores invalid AUCTION_DURATION and uses AUCTION_INTERVAL", func(t *testing.T) {
		t.Setenv(envAuctionDuration, "not-a-duration")
		t.Setenv(envAuctionInterval, "3s")

		if got := GetAuctionDuration(); got != 3*time.Second {
			t.Fatalf("GetAuctionDuration() = %s, want 3s", got)
		}
	})

	t.Run("defaults to 5 minutes", func(t *testing.T) {
		t.Setenv(envAuctionDuration, "")
		t.Setenv(envAuctionInterval, "")

		if got := GetAuctionDuration(); got != defaultAuctionDuration {
			t.Fatalf("GetAuctionDuration() = %s, want %s", got, defaultAuctionDuration)
		}
	})

	t.Run("rejects non positive durations", func(t *testing.T) {
		t.Setenv(envAuctionDuration, "0s")
		t.Setenv(envAuctionInterval, "-1s")

		if got := GetAuctionDuration(); got != defaultAuctionDuration {
			t.Fatalf("GetAuctionDuration() = %s, want %s", got, defaultAuctionDuration)
		}
	})
}

func TestCreateAuctionClosesAutomatically(t *testing.T) {
	t.Setenv(envAuctionDuration, "200ms")
	t.Setenv(envAuctionInterval, "5m")

	events := make(chan startedCommand, 64)
	mt := newMockAuctionTest(t, events)

	mt.Run("inserts active auction and updates status to completed", func(mt *mtest.T) {
		mt.AddMockResponses(acknowledgedWrite(), acknowledgedWrite(), acknowledgedWrite(), acknowledgedWrite())

		repo, closed := newRepository(mt.Coll)
		auction := newTestAuction(t)

		started := time.Now()
		if err := repo.CreateAuction(context.Background(), auction); err != nil {
			mt.Fatalf("CreateAuction() unexpected error: %v", err)
		}
		if elapsed := time.Since(started); elapsed >= 150*time.Millisecond {
			mt.Fatalf("CreateAuction blocked the caller for %s", elapsed)
		}

		insertEvt := waitForCommand(mt, events, "insert", time.Second)
		assertInsertedAuction(mt, insertEvt, auction, auction_entity.Active)

		updateEvt := waitForCommand(mt, events, "update", 3*time.Second)
		elapsed := time.Since(started)
		if elapsed < 150*time.Millisecond {
			mt.Fatalf("auction closed before AUCTION_DURATION elapsed: %s", elapsed)
		}
		if elapsed > 3*time.Second {
			mt.Fatalf("auction took too long to close: %s", elapsed)
		}
		assertCompletedUpdate(mt, updateEvt, auction.Id)
		waitUntilClosed(mt, closed)
	})
}

func TestCreateAuctionUsesAuctionIntervalWhenDurationIsUnset(t *testing.T) {
	t.Setenv(envAuctionDuration, "")
	t.Setenv(envAuctionInterval, "200ms")

	events := make(chan startedCommand, 64)
	mt := newMockAuctionTest(t, events)

	mt.Run("closes with AUCTION_INTERVAL", func(mt *mtest.T) {
		mt.AddMockResponses(acknowledgedWrite(), acknowledgedWrite(), acknowledgedWrite(), acknowledgedWrite())

		repo, closed := newRepository(mt.Coll)
		auction := newTestAuction(t)

		started := time.Now()
		if err := repo.CreateAuction(context.Background(), auction); err != nil {
			mt.Fatalf("CreateAuction() unexpected error: %v", err)
		}

		updateEvt := waitForCommand(mt, events, "update", 3*time.Second)
		if elapsed := time.Since(started); elapsed < 150*time.Millisecond {
			mt.Fatalf("auction closed before AUCTION_INTERVAL elapsed: %s", elapsed)
		}
		assertCompletedUpdate(mt, updateEvt, auction.Id)
		waitUntilClosed(mt, closed)
	})
}

func TestCreateAuctionDoesNotCloseWhenInsertFails(t *testing.T) {
	t.Setenv(envAuctionDuration, "200ms")
	t.Setenv(envAuctionInterval, "")

	events := make(chan startedCommand, 64)
	mt := newMockAuctionTest(t, events)

	mt.Run("failed insert does not schedule the closer", func(mt *mtest.T) {
		mt.AddMockResponses(mtest.CreateWriteErrorsResponse(mtest.WriteError{
			Index:   0,
			Code:    11000,
			Message: "insert failed",
		}))

		repo := &AuctionRepository{Collection: mt.Coll}
		auction := newTestAuction(t)

		if err := repo.CreateAuction(context.Background(), auction); err == nil {
			mt.Fatal("CreateAuction() expected an error")
		}

		timer := time.NewTimer(400 * time.Millisecond)
		defer timer.Stop()
		for {
			select {
			case evt := <-events:
				if evt.name == "update" {
					mt.Fatalf("update command sent after a failed insert: %s", evt.command)
				}
			case <-timer.C:
				return
			}
		}
	})
}

func TestCreateAuctionClosesOnRealMongoWhenAvailable(t *testing.T) {
	uri := os.Getenv("MONGODB_URL")
	if uri == "" {
		uri = "mongodb://localhost:27017"
	}

	connectCtx, connectCancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer connectCancel()

	client, err := mongo.Connect(connectCtx, options.Client().
		ApplyURI(uri).
		SetServerSelectionTimeout(400*time.Millisecond).
		SetConnectTimeout(400*time.Millisecond))
	if err != nil {
		t.Skipf("MongoDB is not available at %s: %v", uri, err)
	}

	pingCtx, pingCancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	err = client.Ping(pingCtx, nil)
	pingCancel()
	if err != nil {
		_ = client.Disconnect(context.Background())
		t.Skipf("MongoDB is not available at %s: %v", uri, err)
	}
	t.Cleanup(func() {
		_ = client.Disconnect(context.Background())
	})

	t.Setenv(envAuctionDuration, "300ms")
	t.Setenv(envAuctionInterval, "5m")

	db := client.Database("auctions_autoclosing_test")
	t.Cleanup(func() {
		dropCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = db.Drop(dropCtx)
	})

	repo := NewAuctionRepository(db)
	auction := newTestAuction(t)

	if err := repo.CreateAuction(context.Background(), auction); err != nil {
		t.Fatalf("CreateAuction() unexpected error: %v", err)
	}

	created, findErr := repo.FindAuctionById(context.Background(), auction.Id)
	if findErr != nil {
		t.Fatalf("FindAuctionById() unexpected error: %v", findErr)
	}
	if created.Status != auction_entity.Active {
		t.Fatalf("status after create = %d, want Active (%d)", created.Status, auction_entity.Active)
	}

	deadline := time.Now().Add(4 * time.Second)
	var closed *auction_entity.Auction
	for {
		closed, findErr = repo.FindAuctionById(context.Background(), auction.Id)
		if findErr == nil && closed.Status == auction_entity.Completed {
			break
		}
		if time.Now().After(deadline) {
			status := auction_entity.AuctionStatus(-1)
			if closed != nil {
				status = closed.Status
			}
			t.Fatalf("auction was not closed automatically, status=%d err=%v", status, findErr)
		}
		time.Sleep(20 * time.Millisecond)
	}

	if closed.Id != auction.Id || closed.ProductName != auction.ProductName {
		t.Fatalf("closed auction = %+v, want id %s", closed, auction.Id)
	}
}

func newMockAuctionTest(t *testing.T, events chan<- startedCommand) *mtest.T {
	t.Helper()

	monitor := &event.CommandMonitor{
		Started: func(_ context.Context, evt *event.CommandStartedEvent) {
			command := append(bson.Raw(nil), evt.Command...)
			select {
			case events <- startedCommand{name: evt.CommandName, command: command}:
			default:
			}
		},
	}

	return mtest.New(t, mtest.NewOptions().
		ClientType(mtest.Mock).
		ClientOptions(options.Client().SetMonitor(monitor)))
}

func newRepository(collection *mongo.Collection) (*AuctionRepository, <-chan struct{}) {
	closed := make(chan struct{})
	return &AuctionRepository{
		Collection: collection,
		afterClose: func(string) {
			close(closed)
		},
	}, closed
}

func waitUntilClosed(t testing.TB, closed <-chan struct{}) {
	t.Helper()

	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("auction closer goroutine did not finish")
	}
}

func newTestAuction(t testing.TB) *auction_entity.Auction {
	t.Helper()

	auction, err := auction_entity.CreateAuction(
		"Notebook Gamer",
		"Eletronicos",
		"Notebook em otimo estado de uso",
		auction_entity.New,
	)
	if err != nil {
		t.Fatalf("CreateAuction entity error: %v", err)
	}
	return auction
}

func acknowledgedWrite() bson.D {
	return mtest.CreateSuccessResponse(
		bson.E{Key: "n", Value: int32(1)},
		bson.E{Key: "nModified", Value: int32(1)},
	)
}

func waitForCommand(t testing.TB, events <-chan startedCommand, name string, timeout time.Duration) startedCommand {
	t.Helper()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		select {
		case evt := <-events:
			if evt.name == name {
				return evt
			}
		case <-timer.C:
			t.Fatalf("timed out after %s waiting for %s command", timeout, name)
		}
	}
}

func assertInsertedAuction(t testing.TB, evt startedCommand, auction *auction_entity.Auction, status auction_entity.AuctionStatus) {
	t.Helper()

	cmd := mustMap(t, evt.command)
	documents, ok := asSlice(cmd["documents"])
	if !ok || len(documents) != 1 {
		t.Fatalf("insert documents = %#v", cmd["documents"])
	}
	doc := mustDocument(t, documents[0])
	if id, _ := doc["_id"].(string); id != auction.Id {
		t.Fatalf("inserted _id = %#v, want %s", doc["_id"], auction.Id)
	}
	if name, _ := doc["product_name"].(string); name != auction.ProductName {
		t.Fatalf("inserted product_name = %#v, want %s", doc["product_name"], auction.ProductName)
	}
	assertStatus(t, doc["status"], status)
}

func assertCompletedUpdate(t testing.TB, evt startedCommand, auctionID string) {
	t.Helper()

	cmd := mustMap(t, evt.command)
	updates, ok := asSlice(cmd["updates"])
	if !ok || len(updates) != 1 {
		t.Fatalf("update updates = %#v command=%s", cmd["updates"], evt.command)
	}

	update := mustDocument(t, updates[0])
	filter := mustDocument(t, update["q"])
	if id, _ := filter["_id"].(string); id != auctionID {
		t.Fatalf("update filter = %#v, want _id %s", filter, auctionID)
	}

	replacement := mustDocument(t, update["u"])
	setDoc, exists := replacement["$set"]
	if !exists {
		t.Fatalf("update payload has no $set: %#v", replacement)
	}
	set := mustDocument(t, setDoc)
	assertStatus(t, set["status"], auction_entity.Completed)

	if multi, ok := update["multi"].(bool); ok && multi {
		t.Fatalf("update multi = true, want a single-auction update")
	}
}

func assertStatus(t testing.TB, value interface{}, want auction_entity.AuctionStatus) {
	t.Helper()

	got, ok := asInt64(value)
	if !ok {
		t.Fatalf("status = %#v (%T), want %d", value, value, want)
	}
	if got != int64(want) {
		t.Fatalf("status = %d, want %d", got, want)
	}
}

func mustMap(t testing.TB, raw bson.Raw) bson.M {
	t.Helper()

	var doc bson.M
	if err := bson.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal command: %v raw=%s", err, raw)
	}
	return doc
}

func mustDocument(t testing.TB, value interface{}) bson.M {
	t.Helper()

	doc, ok := asDocument(value)
	if !ok {
		t.Fatalf("value is not a document: %#v (%T)", value, value)
	}
	return doc
}

func asDocument(value interface{}) (bson.M, bool) {
	switch doc := value.(type) {
	case bson.M:
		return doc, true
	case bson.D:
		out := make(bson.M, len(doc))
		for _, element := range doc {
			out[element.Key] = element.Value
		}
		return out, true
	default:
		return nil, false
	}
}

func asSlice(value interface{}) ([]interface{}, bool) {
	switch items := value.(type) {
	case bson.A:
		return []interface{}(items), true
	case []interface{}:
		return items, true
	default:
		return nil, false
	}
}

func asInt64(value interface{}) (int64, bool) {
	switch number := value.(type) {
	case int32:
		return int64(number), true
	case int64:
		return number, true
	case int:
		return int64(number), true
	case float64:
		return int64(number), true
	default:
		return 0, false
	}
}
