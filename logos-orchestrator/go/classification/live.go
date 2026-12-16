package classification

import (
	"context"
	"database/sql"
	"errors"
	"sync"

	"logos.local/gateway/minilm"
)

// LiveCatalog reads model weights in one database snapshot. Description vectors
// are shared across requests. Query vectors remain request-local.
type LiveCatalog struct {
	DB           *sql.DB
	Encoder      Encoder
	mu           sync.Mutex
	descriptions map[string][]float32
}

func (l *LiveCatalog) Reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	clear(l.descriptions)
}

func (l *LiveCatalog) Rank(ctx context.Context, p Policy, allowed map[int64]bool, prompt, system string) ([]Candidate, error) {
	if len(allowed) == 0 {
		return nil, nil
	}
	rows, err := l.DB.QueryContext(ctx, `SELECT id,coalesce(weight_latency,0),coalesce(weight_accuracy,0),coalesce(weight_cost,0),coalesce(weight_quality,0),tags,coalesce(description,'') FROM models ORDER BY id`)
	if err != nil {
		return nil, err
	}
	var models []Model
	live := make(map[string]bool)
	for rows.Next() {
		var m Model
		if err = rows.Scan(&m.ID, &m.Latency, &m.Accuracy, &m.Cost, &m.Quality, &m.Tags, &m.Description); err != nil {
			rows.Close()
			return nil, err
		}
		live[m.Description] = true
		if allowed[m.ID] {
			models = append(models, m)
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	// Encode a changed description once. Release the database connection before
	// performing CPU work and release this lock before encoding the caller prompt.
	l.mu.Lock()
	if l.descriptions == nil {
		l.descriptions = make(map[string][]float32)
	}
	for text := range l.descriptions {
		if !live[text] {
			delete(l.descriptions, text)
		}
	}
	c := Catalog{models: models, encoder: l.Encoder, vectors: make(map[int64][]float32, len(models))}
	for _, m := range models {
		vector, ok := l.descriptions[m.Description]
		if !ok {
			vector, err = l.Encoder.Encode(ctx, modelText("passage:", m.Description))
			if err != nil {
				l.mu.Unlock()
				return nil, err
			}
			if len(vector) != minilm.Width {
				l.mu.Unlock()
				return nil, errors.New("invalid model embedding dimensions")
			}
			l.descriptions[m.Description] = vector
		}
		c.vectors[m.ID] = vector
	}
	l.mu.Unlock()
	return c.Rank(ctx, p, nil, prompt, system, false)
}
