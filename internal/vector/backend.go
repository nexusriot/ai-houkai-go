package vector

import "context"

// Item is a unit stored in the vector backend.
type Item struct {
	ID        string
	Content   string
	Embedding []float32
	Metadata  map[string]string
}

// Hit is a query result from the vector backend.
type Hit struct {
	Item
	Similarity float32
}

// MetadataPatch is the metadata to change on one item.
type MetadataPatch struct {
	ID   string
	Meta map[string]string
}

// Backend abstracts the vector database.
type Backend interface {
	// Add upserts one or more items.
	Add(ctx context.Context, items []Item) error
	// Query returns up to k nearest neighbours to the given embedding.
	Query(ctx context.Context, embedding []float32, k int) ([]Hit, error)
	// Get fetches items by ID. Missing IDs are silently omitted.
	Get(ctx context.Context, ids []string) ([]Item, error)
	// All returns every item (used by ReflectionEngine for clustering).
	All(ctx context.Context) ([]Item, error)
	// SearchDocuments returns up to limit items whose document text contains
	// substr, ignoring case and apostrophes.
	SearchDocuments(ctx context.Context, substr string, limit int) ([]Item, error)
	// SearchMetadata returns up to limit items whose metadata matches every
	// key/value in where (exact match — chromem-go's Where has no range
	// operators). Lets a hot-path lookup like the pinned working set filter
	// inside the store instead of loading every row into Go. An empty where
	// matches nothing rather than everything, so a caller cannot accidentally
	// scan the collection through this door.
	SearchMetadata(ctx context.Context, where map[string]string, limit int) ([]Item, error)
	// UpdateMetadata patches the metadata of an existing item.
	UpdateMetadata(ctx context.Context, id string, meta map[string]string) error
	// UpdateMetadataMany is UpdateMetadata for several items in one locked
	// step, in order. It stops at the first that fails and returns how many
	// were written before it.
	UpdateMetadataMany(ctx context.Context, patches []MetadataPatch) (int, error)
	// Delete removes items by ID.
	Delete(ctx context.Context, ids []string) error
	// Count returns the total number of stored items.
	Count(ctx context.Context) (int, error)
	// Close flushes / releases resources.
	Close() error
}

// FilteredQuerier is implemented by backends that can look for neighbours
// among the rows whose metadata matches every pair of where, instead of
// among all of them. A store working within a scope asks through it, so that
// the k it is given are the scope's nearest and not what is left of the
// collection's.
type FilteredQuerier interface {
	QueryWhere(ctx context.Context, embedding []float32, k int, where map[string]string) ([]Hit, error)
}
