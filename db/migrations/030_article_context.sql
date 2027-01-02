CREATE TABLE withheld_articles (
    article_id uuid PRIMARY KEY REFERENCES articles(id) ON DELETE CASCADE,
    reason text NOT NULL
);
INSERT INTO withheld_articles(article_id,reason)
SELECT a.id,'Calendar schedule imported as news'
FROM articles a JOIN sources s ON s.id=a.source_id
WHERE s.name='Biquote' AND a.title='BCB Focus Market Report'
  AND a.published_at >= '2027-01-04 00:00:00+00' AND a.published_at < '2027-01-05 00:00:00+00';

CREATE VIEW published_articles AS
SELECT a.* FROM articles a
WHERE (a.published_at IS NULL OR a.published_at<=now())
  AND NOT EXISTS (SELECT FROM withheld_articles w WHERE w.article_id=a.id);

-- Keep inferred links out of the direct alert fan-out path.
CREATE TABLE article_context (
    article_id uuid NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
    entity_id uuid NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
    origin text NOT NULL CHECK (origin IN ('fallback','gemini')),
    PRIMARY KEY (article_id, origin, entity_id)
);
CREATE INDEX article_context_entity_idx ON article_context(entity_id,article_id);

CREATE VIEW feed_entities AS
SELECT article_id, entity_id FROM article_entities
UNION ALL
SELECT c.article_id, c.entity_id FROM article_context c
WHERE c.origin = 'gemini' OR (
    NOT EXISTS (SELECT FROM article_entities d WHERE d.article_id=c.article_id)
    AND NOT EXISTS (SELECT FROM article_context g WHERE g.article_id=c.article_id AND g.origin='gemini')
);

CREATE TABLE knowledge_term_periods (
    name text NOT NULL,
    type text NOT NULL,
    active_from date,
    inactive_from date,
    PRIMARY KEY(name,type),
    CHECK (active_from IS NULL OR inactive_from IS NULL OR active_from < inactive_from)
);
INSERT INTO knowledge_term_periods(name,type,inactive_from)
VALUES ('Janet Yellen','person','2025-01-20'),('Yellen','person','2025-01-20'),
       ('Christine Lagarde','person','2027-02-08'),('Lagarde','person','2027-02-08'),
       ('Tiff Macklem','person','2027-06-03'),('Macklem','person','2027-06-03');

---- create above / drop below ----
DROP TABLE knowledge_term_periods;
DROP VIEW feed_entities;
DROP TABLE article_context;
DROP VIEW published_articles;
DROP TABLE withheld_articles;
