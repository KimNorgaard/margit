-- Creates the roles and the database of the full development stack. The
-- postgres image runs it once, on an empty volume.
\set owner_password `cat /config/postgres/owner-password`
\set serve_password `cat /config/postgres/serve-password`
CREATE ROLE forge_owner LOGIN PASSWORD :'owner_password';
CREATE ROLE forge_serve LOGIN PASSWORD :'serve_password';
CREATE DATABASE forge OWNER forge_owner;
