-- Apply to an existing database if Domains.domain is still varchar(128).
ALTER TABLE Domains MODIFY domain varchar(253) CHARACTER SET utf8 COLLATE utf8_unicode_ci NOT NULL;
