CREATE TABLE article_explanations (
    article_id uuid PRIMARY KEY REFERENCES articles(id) ON DELETE CASCADE,
    source_hash bytea NOT NULL,
    answer text NOT NULL CHECK (btrim(answer) <> ''),
    generated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE calendar_event_explanations (
    calendar_event_id uuid PRIMARY KEY REFERENCES calendar_events(id) ON DELETE CASCADE,
    source_hash bytea NOT NULL,
    answer text NOT NULL CHECK (btrim(answer) <> ''),
    generated_at timestamptz NOT NULL DEFAULT now()
);

---- create above / drop below ----
DROP TABLE article_explanations;
DROP TABLE calendar_event_explanations;
