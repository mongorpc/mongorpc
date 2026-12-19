package mongorpc

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// preImageState tracks the collections whose change stream pre-images this
// process has already turned on (or failed to).
type preImageState struct {
	enabled bool
	done    sync.Map // "database\x00collection" -> struct{}
}

// SetWatchPreImages controls whether a Watch by a caller subject to rules
// turns on changeStreamPreAndPostImages for the watched collection. With
// pre-images, delete events carry the deleted document, so read rules that
// check a field (such as existing.owner == auth.userId) can let the owner see
// the delete. Requires MongoDB 6.0 or later and the collMod privilege.
func (s *Server) SetWatchPreImages(enabled bool) {
	s.preImages.enabled = enabled
}

// ensurePreImages turns on changeStreamPreAndPostImages for a collection,
// once per process. Failures are logged and Watch carries on: deletes then
// fall back to the checks in changeAllowed.
func (s *Server) ensurePreImages(ctx context.Context, database, collection string) {
	if !s.preImages.enabled {
		return
	}
	key := database + "\x00" + collection
	if _, ok := s.preImages.done.Load(key); ok {
		return
	}

	db := s.db.Client().Database(database)
	cmd := bson.D{
		{Key: "collMod", Value: collection},
		{Key: "changeStreamPreAndPostImages", Value: bson.D{{Key: "enabled", Value: true}}},
	}
	err := db.RunCommand(ctx, cmd).Err()
	if isNamespaceNotFound(err) {
		// Create the collection with pre-images on; another caller may win
		// the race, so try collMod once more if it already exists.
		opts := options.CreateCollection().SetChangeStreamPreAndPostImages(bson.D{{Key: "enabled", Value: true}})
		if err = db.CreateCollection(ctx, collection, opts); err != nil {
			err = db.RunCommand(ctx, cmd).Err()
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return // the caller went away; try again on the next Watch
		}
		slog.Warn("Could not turn on change stream pre-images; deletes reach live queries only when the read rule allows them by _id or the stream saw the document",
			"database", database, "collection", collection, "error", err)
	} else {
		slog.Info("Turned on change stream pre-images for rule-checked deletes", "database", database, "collection", collection)
	}
	s.preImages.done.Store(key, struct{}{})
}

// isNamespaceNotFound reports whether a command failed because the
// collection does not exist.
func isNamespaceNotFound(err error) bool {
	var se mongo.ServerError
	return err != nil && errors.As(err, &se) && se.HasErrorCode(26) // NamespaceNotFound
}
