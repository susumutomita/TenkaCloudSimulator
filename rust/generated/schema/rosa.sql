CREATE TABLE rosa_scope (singleton INTEGER PRIMARY KEY CHECK(singleton=1), owner TEXT NOT NULL);
CREATE TABLE rosa_clusters (
            seq INTEGER PRIMARY KEY AUTOINCREMENT,
            id TEXT NOT NULL UNIQUE, name TEXT NOT NULL UNIQUE, created TEXT NOT NULL,
            region TEXT NOT NULL, installer TEXT NOT NULL,
            multi_az INTEGER NOT NULL CHECK (multi_az IN (0,1)),
            workers INTEGER NOT NULL CHECK (workers BETWEEN 2 AND 12 AND (multi_az=0 OR workers%3=0))
        );
