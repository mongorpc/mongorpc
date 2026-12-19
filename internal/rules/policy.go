package rules

import (
	"strings"

	mongorpcv1 "github.com/mongorpc/mongorpc/gen/mongorpc/v1"
)

// OpAdmin covers schema and server management: collections, indexes,
// databases and stats. Only verified admins, or an explicit "admin" rule,
// may perform it.
const OpAdmin Operation = "admin"

// Check is one rules evaluation that an RPC must pass.
type Check struct {
	Operation  Operation
	Database   string
	Collection string
	DocumentID string
	Incoming   map[string]interface{}
	// PerDocument marks a check whose rule, when it reads `existing`, is
	// evaluated by the handler against each document it returns, updates
	// or deletes, with `existing` set to that document. The interceptor
	// does not evaluate such a rule: without the document a rule such as
	// `existing.owner == auth.userId` cannot be decided.
	PerDocument bool
}

// mongoRPCService is the method prefix of the MongoRPC service.
const mongoRPCService = "/mongorpc.v1.MongoRPC/"

// passthroughServices are infrastructure services that expose no data and
// are not subject to rules.
var passthroughServices = []string{
	"/grpc.reflection.v1.ServerReflection/",
	"/grpc.reflection.v1alpha.ServerReflection/",
	"/grpc.health.v1.Health/",
}

// isPassthrough reports whether fullMethod belongs to a service that is not
// subject to rules.
func isPassthrough(fullMethod string) bool {
	for _, prefix := range passthroughServices {
		if strings.HasPrefix(fullMethod, prefix) {
			return true
		}
	}
	return false
}

// PlanChecks lists the rules checks a MongoRPC request must pass. It
// returns ok=false for any method or request type it does not know, which
// callers must treat as a denial. An empty list with ok=true means the RPC
// touches no data (transaction control).
func PlanChecks(fullMethod string, req interface{}) (checks []Check, ok bool) {
	if !strings.HasPrefix(fullMethod, mongoRPCService) {
		return nil, false
	}
	method := strings.TrimPrefix(fullMethod, mongoRPCService)

	one := func(op Operation, db, coll string) []Check {
		return []Check{{Operation: op, Database: db, Collection: coll}}
	}
	perDoc := func(db, coll string) []Check {
		return []Check{{Operation: OpRead, Database: db, Collection: coll, PerDocument: true}}
	}

	switch r := req.(type) {
	// Single-document CRUD.
	case *mongorpcv1.GetDocumentRequest:
		return expect(method, "GetDocument", []Check{{Operation: OpRead, Database: r.GetDatabase(), Collection: r.GetCollection(), DocumentID: r.GetId().GetHex(), PerDocument: true}})
	case *mongorpcv1.ListDocumentsRequest:
		return expect(method, "ListDocuments", perDoc(r.GetDatabase(), r.GetCollection()))
	case *mongorpcv1.CreateDocumentRequest:
		return expect(method, "CreateDocument", []Check{{Operation: OpCreate, Database: r.GetDatabase(), Collection: r.GetCollection(), Incoming: documentToMap(r.GetDocument())}})
	case *mongorpcv1.UpdateDocumentRequest:
		return expect(method, "UpdateDocument", []Check{{Operation: OpUpdate, Database: r.GetDatabase(), Collection: r.GetCollection(), DocumentID: r.GetId().GetHex(), Incoming: updateSpecToMap(r.GetUpdate()), PerDocument: true}})
	case *mongorpcv1.DeleteDocumentRequest:
		return expect(method, "DeleteDocument", []Check{{Operation: OpDelete, Database: r.GetDatabase(), Collection: r.GetCollection(), DocumentID: r.GetId().GetHex(), PerDocument: true}})

	// Reads and queries.
	case *mongorpcv1.BatchGetDocumentsRequest:
		return expect(method, "BatchGetDocuments", perDoc(r.GetDatabase(), r.GetCollection()))
	case *mongorpcv1.RunQueryRequest:
		q := r.GetQuery()
		return expect(method, "RunQuery", perDoc(q.GetDatabase(), q.GetCollection()))
	case *mongorpcv1.AggregateRequest:
		p := r.GetPipeline()
		checks := one(OpRead, p.GetDatabase(), p.GetCollection())
		checks = append(checks, pipelineChecks(p.GetDatabase(), p.GetStages())...)
		return expect(method, "Aggregate", checks)
	case *mongorpcv1.CountDocumentsRequest:
		return expect(method, "CountDocuments", one(OpRead, r.GetDatabase(), r.GetCollection()))
	case *mongorpcv1.DistinctRequest:
		return expect(method, "Distinct", one(OpRead, r.GetDatabase(), r.GetCollection()))
	case *mongorpcv1.WatchRequest:
		return expect(method, "Watch", perDoc(r.GetDatabase(), r.GetCollection()))
	case *mongorpcv1.WatchDatabaseRequest:
		// A database-wide change stream sees every collection, so it cannot
		// be scoped by per-collection rules.
		return expect(method, "WatchDatabase", one(OpAdmin, r.GetDatabase(), ""))

	// Multi-document writes.
	case *mongorpcv1.InsertManyRequest:
		docs := r.GetDocuments()
		checks := make([]Check, 0, len(docs))
		for _, d := range docs {
			checks = append(checks, Check{Operation: OpCreate, Database: r.GetDatabase(), Collection: r.GetCollection(), Incoming: documentToMap(d)})
		}
		if len(checks) == 0 {
			checks = one(OpCreate, r.GetDatabase(), r.GetCollection())
		}
		return expect(method, "InsertMany", checks)
	case *mongorpcv1.UpdateManyRequest:
		return expect(method, "UpdateMany", []Check{{Operation: OpUpdate, Database: r.GetDatabase(), Collection: r.GetCollection(), Incoming: updateSpecToMap(r.GetUpdate()), PerDocument: true}})
	case *mongorpcv1.DeleteManyRequest:
		return expect(method, "DeleteMany", []Check{{Operation: OpDelete, Database: r.GetDatabase(), Collection: r.GetCollection(), PerDocument: true}})
	case *mongorpcv1.BulkWriteRequest:
		return expect(method, "BulkWrite", bulkWriteChecks(r.GetBulkWrite()))
	case *mongorpcv1.FindOneAndUpdateRequest:
		// Returns the document, so it also needs read access.
		return expect(method, "FindOneAndUpdate", []Check{
			{Operation: OpRead, Database: r.GetDatabase(), Collection: r.GetCollection()},
			{Operation: OpUpdate, Database: r.GetDatabase(), Collection: r.GetCollection(), Incoming: updateSpecToMap(r.GetUpdate())},
		})
	case *mongorpcv1.FindOneAndReplaceRequest:
		return expect(method, "FindOneAndReplace", []Check{
			{Operation: OpRead, Database: r.GetDatabase(), Collection: r.GetCollection()},
			{Operation: OpUpdate, Database: r.GetDatabase(), Collection: r.GetCollection(), Incoming: documentToMap(r.GetReplacement())},
		})
	case *mongorpcv1.FindOneAndDeleteRequest:
		return expect(method, "FindOneAndDelete", []Check{
			{Operation: OpRead, Database: r.GetDatabase(), Collection: r.GetCollection()},
			{Operation: OpDelete, Database: r.GetDatabase(), Collection: r.GetCollection()},
		})

	// Transaction control touches no data; the reads and writes made inside
	// a transaction are checked by their own RPCs.
	case *mongorpcv1.BeginTransactionRequest:
		return expect(method, "BeginTransaction", []Check{})
	case *mongorpcv1.CommitTransactionRequest:
		return expect(method, "CommitTransaction", []Check{})
	case *mongorpcv1.AbortTransactionRequest:
		return expect(method, "AbortTransaction", []Check{})

	// Schema and server management.
	case *mongorpcv1.ListCollectionsRequest:
		return expect(method, "ListCollections", one(OpAdmin, r.GetDatabase(), ""))
	case *mongorpcv1.CreateCollectionRequest:
		return expect(method, "CreateCollection", one(OpAdmin, r.GetDatabase(), r.GetCollection()))
	case *mongorpcv1.DropCollectionRequest:
		return expect(method, "DropCollection", one(OpAdmin, r.GetDatabase(), r.GetCollection()))
	case *mongorpcv1.RenameCollectionRequest:
		return expect(method, "RenameCollection", []Check{
			{Operation: OpAdmin, Database: r.GetDatabase(), Collection: r.GetCollection()},
			{Operation: OpAdmin, Database: r.GetDatabase(), Collection: r.GetNewName()},
		})
	case *mongorpcv1.ListIndexesRequest:
		return expect(method, "ListIndexes", one(OpAdmin, r.GetDatabase(), r.GetCollection()))
	case *mongorpcv1.CreateIndexRequest:
		return expect(method, "CreateIndex", one(OpAdmin, r.GetDatabase(), r.GetCollection()))
	case *mongorpcv1.DropIndexRequest:
		return expect(method, "DropIndex", one(OpAdmin, r.GetDatabase(), r.GetCollection()))
	case *mongorpcv1.ListDatabasesRequest:
		return expect(method, "ListDatabases", one(OpAdmin, "", ""))
	case *mongorpcv1.DropDatabaseRequest:
		return expect(method, "DropDatabase", one(OpAdmin, r.GetDatabase(), ""))
	case *mongorpcv1.DatabaseStatsRequest:
		return expect(method, "DatabaseStats", one(OpAdmin, r.GetDatabase(), ""))
	case *mongorpcv1.CollectionStatsRequest:
		return expect(method, "CollectionStats", one(OpAdmin, r.GetDatabase(), r.GetCollection()))
	}
	return nil, false
}

// expect guards against a request type arriving on a method it does not
// belong to, so a mapping can never be borrowed by another RPC.
func expect(method, want string, checks []Check) ([]Check, bool) {
	if method != want {
		return nil, false
	}
	return checks, true
}

// pipelineChecks adds checks for aggregation stages that read or write
// collections other than the pipeline's own.
func pipelineChecks(db string, stages []*mongorpcv1.PipelineStage) []Check {
	var checks []Check
	for _, s := range stages {
		switch {
		case s.GetLookup() != nil:
			checks = append(checks, Check{Operation: OpRead, Database: db, Collection: s.GetLookup().GetFrom()})
			checks = append(checks, pipelineChecks(db, s.GetLookup().GetPipeline())...)
		case s.GetGraphLookup() != nil:
			checks = append(checks, Check{Operation: OpRead, Database: db, Collection: s.GetGraphLookup().GetFrom()})
		case s.GetUnionWith() != nil:
			checks = append(checks, Check{Operation: OpRead, Database: db, Collection: s.GetUnionWith().GetCollection()})
			checks = append(checks, pipelineChecks(db, s.GetUnionWith().GetPipeline())...)
		case s.GetFacet() != nil:
			for _, sub := range s.GetFacet().GetFacets() {
				checks = append(checks, pipelineChecks(db, sub.GetStages())...)
			}
		case s.GetOut() != nil:
			// $out replaces a whole collection, possibly in another database.
			outDB := s.GetOut().GetDatabase()
			if outDB == "" {
				outDB = db
			}
			checks = append(checks, Check{Operation: OpAdmin, Database: outDB, Collection: s.GetOut().GetCollection()})
		case s.GetMerge() != nil:
			intoDB := s.GetMerge().GetIntoDatabase()
			if intoDB == "" {
				intoDB = db
			}
			checks = append(checks, Check{Operation: OpAdmin, Database: intoDB, Collection: s.GetMerge().GetIntoCollection()})
		case s.GetRaw() != nil:
			// A raw stage can do anything ($out, $merge, $lookup), so its
			// effects cannot be checked against collection rules.
			checks = append(checks, Check{Operation: OpAdmin, Database: db})
		}
	}
	return checks
}

// bulkWriteChecks maps each bulk operation to the rule it needs.
func bulkWriteChecks(bw *mongorpcv1.BulkWrite) []Check {
	db, coll := bw.GetDatabase(), bw.GetCollection()
	var checks []Check
	for _, op := range bw.GetOperations() {
		switch o := op.GetOperation().(type) {
		case *mongorpcv1.BulkWriteOperation_Insert:
			checks = append(checks, Check{Operation: OpCreate, Database: db, Collection: coll, Incoming: documentToMap(o.Insert.GetDocument())})
		case *mongorpcv1.BulkWriteOperation_Update:
			checks = append(checks, Check{Operation: OpUpdate, Database: db, Collection: coll, Incoming: updateSpecToMap(o.Update.GetUpdate())})
		case *mongorpcv1.BulkWriteOperation_Replace:
			checks = append(checks, Check{Operation: OpUpdate, Database: db, Collection: coll, Incoming: documentToMap(o.Replace.GetReplacement())})
		case *mongorpcv1.BulkWriteOperation_Delete:
			checks = append(checks, Check{Operation: OpDelete, Database: db, Collection: coll})
		default:
			// Unknown or empty operation: require admin so it is denied
			// for ordinary callers.
			checks = append(checks, Check{Operation: OpAdmin, Database: db, Collection: coll})
		}
	}
	if len(checks) == 0 {
		checks = []Check{{Operation: OpUpdate, Database: db, Collection: coll}}
	}
	return checks
}
