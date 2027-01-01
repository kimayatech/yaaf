-- The documents that agents can search, and the passages that a search finds.
CREATE TABLE IF NOT EXISTS knowledge_documents (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    source_id TEXT NOT NULL,
    name TEXT NOT NULL,
    title TEXT NOT NULL,
    url TEXT NOT NULL,
    body TEXT NOT NULL,
    hash TEXT NOT NULL,
    bytes BIGINT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_knowledge_documents_source ON knowledge_documents(source_id, name);
CREATE INDEX IF NOT EXISTS idx_knowledge_documents_tenant ON knowledge_documents(tenant_id);

CREATE TABLE IF NOT EXISTS knowledge_passages (
    document_id TEXT NOT NULL REFERENCES knowledge_documents(id) ON DELETE CASCADE,
    n INT NOT NULL,
    source_id TEXT NOT NULL,
    heading TEXT NOT NULL,
    body TEXT NOT NULL,
    -- The words as English, and as they are for other languages and names.
    words tsvector NOT NULL,
    embedding vector(1536),
    PRIMARY KEY (document_id, n)
);
CREATE INDEX IF NOT EXISTS idx_knowledge_passages_words ON knowledge_passages USING GIN(words);
CREATE INDEX IF NOT EXISTS idx_knowledge_passages_source ON knowledge_passages(source_id);
