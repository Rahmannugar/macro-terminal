package models

import (
	"encoding/json"

	"github.com/google/uuid"
)

type ClaimedJob struct {
	Deferrals int32
	ID        uuid.UUID
	AttemptID uuid.UUID
	ArticleID uuid.UUID
	Attempts  int32
}

type ContentTarget struct {
	ArticleID         uuid.UUID
	ArticleURL        string
	SourceID          uuid.UUID
	ConfigurationID   uuid.UUID
	ConfigurationType string
	Config            json.RawMessage
	SourceName        string
	SourceType        string
}
