package models

import (
	"time"

	"github.com/google/uuid"
)

type ClaimedJob struct {
	ID        uuid.UUID
	AttemptID uuid.UUID
	ArticleID uuid.UUID
	Attempts  int32
	StartedAt time.Time
}

type Article struct {
	ID          uuid.UUID
	Title       string
	Content     string
	PublishedAt *time.Time
}
