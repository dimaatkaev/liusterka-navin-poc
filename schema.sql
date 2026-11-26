-- Схема базы PoC (SQLite). Одна база на все этапы: сбор, истории,
-- извлечение, пересказы, судья, разметка и журнал вызовов моделей.
PRAGMA journal_mode = WAL;
PRAGMA foreign_keys = ON;

-- Источники: RSS/Atom или sitemap (для сайтов без ленты: Plan B, Nasha Niva).
CREATE TABLE sources (
    id           INTEGER PRIMARY KEY,
    source_set   TEXT NOT NULL,              -- product, extra, catalog
    name         TEXT NOT NULL,
    group_name   TEXT,                       -- дайджест или страна/тема каталога
    site         TEXT,
    feed_url     TEXT NOT NULL UNIQUE,
    kind         TEXT NOT NULL DEFAULT 'rss' CHECK (kind IN ('rss', 'sitemap')),
    lang         TEXT,                       -- из ленты, может быть пустым
    active       INTEGER NOT NULL DEFAULT 1,
    last_polled  TEXT,
    last_ok      TEXT,
    last_error   TEXT
);

-- Статьи. text_status показывает, удалось ли скачать полный текст.
CREATE TABLE articles (
    id           INTEGER PRIMARY KEY,
    source_id    INTEGER NOT NULL REFERENCES sources(id),
    url          TEXT NOT NULL UNIQUE,
    title        TEXT NOT NULL,
    summary      TEXT,                       -- анонс из ленты
    published_at TEXT,
    fetched_at   TEXT NOT NULL,
    lang         TEXT,                       -- определенный нами язык
    text         TEXT,
    text_status  TEXT NOT NULL CHECK (text_status IN ('full', 'teaser', 'failed')),
    content_hash TEXT                        -- для поиска точных дублей
);
CREATE INDEX articles_published ON articles(published_at);

-- Смысловые векторы. На день 2 сравниваем две модели, поэтому ключ — (статья, модель).
CREATE TABLE embeddings (
    article_id   INTEGER NOT NULL REFERENCES articles(id),
    model        TEXT NOT NULL,
    dim          INTEGER NOT NULL,
    vec          BLOB NOT NULL,              -- float32 little-endian
    PRIMARY KEY (article_id, model)
);

-- Истории: статья присоединяется к ближайшей истории за 72 ч, если сходство выше порога.
CREATE TABLE stories (
    id            INTEGER PRIMARY KEY,
    run           TEXT NOT NULL,             -- прогон: модель векторов и порог
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL,
    centroid      BLOB NOT NULL,
    article_count INTEGER NOT NULL DEFAULT 0,
    source_count  INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE story_articles (
    story_id     INTEGER NOT NULL REFERENCES stories(id),
    article_id   INTEGER NOT NULL REFERENCES articles(id),
    similarity   REAL NOT NULL,
    added_at     TEXT NOT NULL,
    PRIMARY KEY (story_id, article_id)
);

-- Извлечение легкой моделью: тема, суть, факты с точными цитатами.
CREATE TABLE extractions (
    article_id   INTEGER PRIMARY KEY REFERENCES articles(id),
    model        TEXT NOT NULL,
    topic        TEXT,
    essence      TEXT,
    facts_json   TEXT NOT NULL               -- [{"text": ..., "quote": ...}]
);

-- Пересказы историй. Перевод ссылается на оригинал через original_id.
CREATE TABLE summaries (
    id           INTEGER PRIMARY KEY,
    story_id     INTEGER NOT NULL REFERENCES stories(id),
    original_id  INTEGER REFERENCES summaries(id),
    lang         TEXT NOT NULL,
    model        TEXT NOT NULL,
    created_at   TEXT NOT NULL
);

-- Утверждения пересказа: ссылка на статью и цитату, проверка цитаты кодом, решение судьи.
CREATE TABLE statements (
    id            INTEGER PRIMARY KEY,
    summary_id    INTEGER NOT NULL REFERENCES summaries(id),
    idx           INTEGER NOT NULL,
    text          TEXT NOT NULL,
    article_id    INTEGER REFERENCES articles(id),
    quote         TEXT,
    quote_found   INTEGER,                   -- 1, если цитата есть в тексте статьи
    judge_model   TEXT,
    judge_verdict TEXT CHECK (judge_verdict IN ('supported', 'partial', 'unsupported')),
    judge_reason  TEXT,                      -- объяснение судьи
    removed       INTEGER NOT NULL DEFAULT 0,
    UNIQUE (summary_id, idx)
);

-- Ручная разметка (день 2 и 4). ref_id указывает на пару статей, историю или утверждение.
CREATE TABLE labels (
    id           INTEGER PRIMARY KEY,
    kind         TEXT NOT NULL CHECK (kind IN ('pair', 'story', 'statement', 'translation')),
    ref_id       TEXT NOT NULL,
    label        TEXT NOT NULL,              -- yes/no или supported/unsupported
    comment      TEXT,
    labeled_at   TEXT NOT NULL,
    UNIQUE (kind, ref_id)
);

-- Журнал каждого вызова модели: из него считаем стоимость и время пакетов.
CREATE TABLE llm_calls (
    id             INTEGER PRIMARY KEY,
    stage          TEXT NOT NULL,            -- embed, extract, summarize, translate, judge
    model          TEXT NOT NULL,
    batch_id       TEXT,
    ref_id         TEXT,
    input_tokens   INTEGER NOT NULL DEFAULT 0,
    output_tokens  INTEGER NOT NULL DEFAULT 0,
    cost_usd       REAL NOT NULL DEFAULT 0,
    submitted_at   TEXT NOT NULL,
    finished_at    TEXT,
    error          TEXT
);
