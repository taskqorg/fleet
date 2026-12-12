#!/bin/bash
# fleet-provision: the only command Fleet's provisioner key may run as root on a project server
# (docs/designs/fleet-project-access.md#recipes). Installed by the owner once per server (access_server_add answers the
# command); each run reads one recipe from SSH_ORIGINAL_COMMAND, checks every argument against a strict pattern and
# refuses anything else. Secrets (a database password) come on standard input, never as arguments.
set -euo pipefail
umask 022
FLEET_PROVISION_VERSION=6
SELF=/usr/local/sbin/fleet-provision
KEYS=/etc/ssh/fleet-keys
ROOTS=/srv/fleet

die() { echo "fleet-provision: $*" >&2; exit 2; }
want() { # want <value> <pattern> <what>
	[[ "$1" =~ $2 ]] || die "bad $3: $1"
}
P_USER='^fleet-[a-z0-9][a-z0-9-]{0,23}$'
P_DBUSER='^fleet_[a-z0-9_]{1,26}$'
P_NAME='^[A-Za-z0-9_$]{1,64}$'
P_TABLES='^(\*|[A-Za-z0-9_$]{1,64}(,[A-Za-z0-9_$]{1,64}){0,199})$'
P_KEY='^[A-Za-z0-9+/]{60,80}={0,2}$'
P_PATHS='^-$|^(ro|rw):/[A-Za-z0-9._/@+-]{1,255}(,(ro|rw):/[A-Za-z0-9._/@+-]{1,255}){0,49}$'
P_TARGET='^[A-Za-z0-9.-]{1,253}:[0-9]{1,5}$'
P_LABEL='^[a-z0-9@._-]{1,64}$'
P_LEVEL='^(read|write)$'
P_PW='^[A-Za-z0-9]{24,64}$'
# PostgreSQL tables: names, or * followed by rules: -name (no access), %name:col:...:!col (by column: SELECT on every
# column but the !col ones, UPDATE on the plain ones for write, no INSERT or DELETE). The =name rule (read only) was
# removed in version 6: a trigger writing a read-only table broke every update of its source.
P_PGNAME='^[a-z_][a-z0-9_]{0,62}$'
# (checked item by item in pg_tables_valid: one regular expression with nested counts is too large for some engines)
PG_TIMEOUT=120s

# pg_tables_valid <tables>: names (at most 200), or * followed by at most 199 rules: -name, %name:col:...:!col.
pg_tables_valid() {
	local s=$1 items t parts c
	[[ -n "$s" && ${#s} -le 16000 && "$s" != *, && "$s" != ,* && "$s" != *,,* ]] || return 1
	IFS=',' read -ra items <<< "$s"
	(( ${#items[@]} >= 1 && ${#items[@]} <= 200 )) || return 1
	if [[ "${items[0]}" == '*' ]]; then
		for t in "${items[@]:1}"; do
			case "$t" in
				-*) [[ "${t:1}" =~ $P_PGNAME ]] || return 1 ;;
				%*)
					[[ "$t" != *: && "$t" != *::* ]] || return 1
					IFS=':' read -ra parts <<< "${t:1}"
					(( ${#parts[@]} >= 2 && ${#parts[@]} <= 101 )) || return 1
					[[ "${parts[0]}" =~ $P_PGNAME ]] || return 1
					for c in "${parts[@]:1}"; do [[ "${c#!}" =~ $P_PGNAME ]] || return 1; done ;;
				*) return 1 ;;
			esac
		done
	else
		for t in "${items[@]}"; do [[ "$t" =~ $P_PGNAME ]] || return 1; done
	fi
}

pg_root() { # the postgres superuser by peer authentication; SQL on standard input, never in arguments
	(cd / && runuser -u postgres -- psql -X -q -v ON_ERROR_STOP=1 "$@")
}

# pg_tables_split <tables>: sets PG_ALL (1 for *), PG_LIST (the named tables), PG_EXCLUDE (no access) and PG_COLS
# (by-column rules, each table:col:...:!col).
pg_tables_split() {
	PG_ALL=0; PG_LIST=(); PG_EXCLUDE=(); PG_COLS=()
	local items t; IFS=',' read -ra items <<< "$1"
	for t in "${items[@]}"; do
		case "$t" in
			'*') PG_ALL=1 ;;
			-*) PG_EXCLUDE+=("${t#-}") ;;
			%*) PG_COLS+=("${t#%}") ;;
			*) PG_LIST+=("$t") ;;
		esac
	done
}

# pg_col_split <table:col:...:!col>: sets PGC_TABLE, PGC_UPDATE (plain columns) and PGC_HIDE (the !col ones).
pg_col_split() {
	PGC_UPDATE=(); PGC_HIDE=()
	local parts c; IFS=':' read -ra parts <<< "$1"
	PGC_TABLE=${parts[0]}
	for c in "${parts[@]:1}"; do
		case "$c" in
			!*) PGC_HIDE+=("${c#!}") ;;
			*) PGC_UPDATE+=("$c") ;;
		esac
	done
}

# pg_quote_list <name>...: 'a', 'b' for an IN list ('' when empty); names already match P_PGNAME.
pg_quote_list() {
	local out="" n
	for n in "$@"; do out+="${out:+, }'$n'"; done
	[[ -n "$out" ]] || out="''"
	printf '%s' "$out"
}

mysql_root() { # the server's administrative login: Debian's maintenance file when present, else root by socket
	if [[ -r /etc/mysql/debian.cnf ]]; then mysql --defaults-file=/etc/mysql/debian.cnf "$@"; else mysql "$@"; fi
}

read_password() {
	local pw
	IFS= read -r pw || true
	[[ "$pw" =~ $P_PW ]] || die "bad password on standard input (not shown)"
	printf '%s' "$pw"
}

reload_sshd() {
	sshd -t || return 1
	systemctl reload ssh 2>/dev/null || systemctl reload sshd 2>/dev/null || service ssh reload
}

# --- recipes -------------------------------------------------------------------------------------------------------

r_version() { echo "fleet-provision $FLEET_PROVISION_VERSION"; }

# os-user <user> <key> <paths>: an SFTP-only user chrooted to /srv/fleet/<user>, each path bind-mounted read-only (ro)
# or read-write (rw) under it by its base name, TCP forwarding only to the local database ports.
r_os_user() {
	local user=$1 key=$2 paths=$3
	want "$user" "$P_USER" user; want "$key" "$P_KEY" key; want "$paths" "$P_PATHS" paths
	local root="$ROOTS/$user" rw=0
	id -u "$user" >/dev/null 2>&1 || useradd --system --no-create-home --home-dir / --shell /usr/sbin/nologin "$user"
	mkdir -p "$root" "$KEYS"
	chown root:root "$ROOTS" "$root"; chmod 0755 "$ROOTS" "$root"
	echo "ssh-ed25519 $key $user" > "$KEYS/$user"; chmod 0644 "$KEYS/$user"
	# Mounts: drop the user's mounts that are no longer wanted, add the wanted ones.
	local wanted=()
	if [[ "$paths" != "-" ]]; then
		IFS=',' read -ra items <<< "$paths"
		for item in "${items[@]}"; do
			local mode=${item%%:*} src=${item#*:}
			[[ "$src" != *..* && ! "$src" =~ (^|/)\.(/|$) && "$src" != / && "$src" != */ ]] || die "bad path: $src"
			[[ -d "$src" ]] || die "no folder: $src"
			local dst; dst="$root/$(basename "$src")"
			wanted+=("$dst")
			[[ "$mode" == rw ]] && rw=1
			mkdir -p "$dst"
			if ! mountpoint -q "$dst"; then mount --bind "$src" "$dst"; fi
			if [[ "$mode" == ro ]]; then mount -o remount,bind,ro "$dst"; else mount -o remount,bind,rw "$dst"; fi
			sed -i "\\#^[^ ]* $dst none bind#d" /etc/fstab
			echo "$src $dst none bind,$mode,x-fleet 0 0" >> /etc/fstab
			# Read for the user: the files' own modes, else an ACL when setfacl exists.
			if ! runuser -u "$user" -- test -r "$src" -a -x "$src"; then
				command -v setfacl >/dev/null || die "$user cannot read $src and setfacl is missing (apt install acl)"
				setfacl -R -m "u:$user:rX" "$src"; setfacl -R -d -m "u:$user:rX" "$src"
				[[ "$mode" == rw ]] && { setfacl -R -m "u:$user:rwX" "$src"; setfacl -R -d -m "u:$user:rwX" "$src"; }
			fi
		done
	fi
	for dst in "$root"/*; do
		[[ -d "$dst" ]] || continue
		local keep=0
		for w in "${wanted[@]+"${wanted[@]}"}"; do [[ "$w" == "$dst" ]] && keep=1; done
		if [[ $keep == 0 ]]; then
			if mountpoint -q "$dst"; then umount "$dst"; fi
			sed -i "\\#^[^ ]* $dst none bind#d" /etc/fstab
			rmdir "$dst" 2>/dev/null || echo "warning: $dst is not empty; left in place, not mounted" >&2
		fi
	done
	local force="internal-sftp -R"
	[[ $rw == 1 ]] && force="internal-sftp"
	cat > "/etc/ssh/sshd_config.d/fleet-$user.conf" <<EOF
# fleet-provision $FLEET_PROVISION_VERSION: Fleet agent access for $user
Match User $user
	AuthorizedKeysFile $KEYS/%u
	ChrootDirectory $root
	ForceCommand $force
	AllowTcpForwarding local
	PermitOpen 127.0.0.1:3306 127.0.0.1:5432
	PermitTTY no
	X11Forwarding no
	AllowAgentForwarding no
	PasswordAuthentication no
EOF
	reload_sshd || { rm -f "/etc/ssh/sshd_config.d/fleet-$user.conf"; reload_sshd; die "sshd refused the configuration for $user"; }
	echo "ok os-user $user"
}

r_revoke_os_user() {
	local user=$1
	want "$user" "$P_USER" user
	local root="$ROOTS/$user"
	pkill -u "$user" 2>/dev/null || true
	if [[ -d "$root" ]]; then
		for dst in "$root"/*; do
			[[ -d "$dst" ]] || continue
			mountpoint -q "$dst" && umount "$dst"
			sed -i "\\#^[^ ]* $dst none bind#d" /etc/fstab
			rmdir "$dst"
		done
		rmdir "$root"
	fi
	rm -f "/etc/ssh/sshd_config.d/fleet-$user.conf" "$KEYS/$user"
	reload_sshd
	id -u "$user" >/dev/null 2>&1 && userdel "$user"
	echo "ok revoke-os-user $user"
}

sql_ident() { printf '`%s`' "$1"; }

# mysql-user <dbuser> <database> <tables> <level>: the password on stdin; exactly SELECT (read) or SELECT, INSERT,
# UPDATE, DELETE (write) on the tables, nothing else.
r_mysql_user() {
	local u=$1 database=$2 tables=$3 level=$4
	want "$u" "$P_DBUSER" "database user"; want "$database" "$P_NAME" database; want "$tables" "$P_TABLES" tables; want "$level" "$P_LEVEL" level
	local pw; pw=$(read_password)
	local privs="SELECT"; [[ "$level" == write ]] && privs="SELECT, INSERT, UPDATE, DELETE"
	local sql="" host
	for host in 127.0.0.1 localhost; do
		sql+="CREATE USER IF NOT EXISTS '$u'@'$host' IDENTIFIED BY '$pw'; ALTER USER '$u'@'$host' IDENTIFIED BY '$pw';"
		sql+="REVOKE ALL PRIVILEGES, GRANT OPTION FROM '$u'@'$host';"
		if [[ "$tables" == "*" ]]; then
			sql+="GRANT $privs ON $(sql_ident "$database").* TO '$u'@'$host';"
		else
			IFS=',' read -ra ts <<< "$tables"
			for t in "${ts[@]}"; do sql+="GRANT $privs ON $(sql_ident "$database").$(sql_ident "$t") TO '$u'@'$host';"; done
		fi
	done
	mysql_root -e "$sql"
	echo "ok mysql-user $u"
}

# mysql-databases: the server's database names (no schema or data), so a grant can name its database without a person
# reading the application's configuration.
r_mysql_databases() {
	command -v mysql >/dev/null || { echo "no mysql client"; return 0; }
	mysql_root -N -B -e "SHOW DATABASES" | grep -Ev '^(information_schema|performance_schema|mysql|sys)$' | sed 's/^/database /'
}

# pg-databases: the server's PostgreSQL database names (no templates, no schema or data).
r_pg_databases() {
	command -v psql >/dev/null && id -u postgres >/dev/null 2>&1 || { echo "no postgresql"; return 0; }
	echo "SELECT datname FROM pg_database WHERE NOT datistemplate AND datname <> 'postgres' ORDER BY 1" | pg_root -A -t | sed 's/^/pgdatabase /'
}

# pg_hba_set <dbuser> <database|->: the user's two pg_hba.conf lines at the top (none for -), then a reload; a rules
# error restores the file.
pg_hba_set() {
	local u=$1 database=$2 hba
	hba=$(echo "SHOW hba_file" | pg_root -A -t)
	[[ -f "$hba" ]] || die "no pg_hba.conf at $hba"
	cp -p "$hba" "$hba.fleet-backup"
	{
		if [[ "$database" != - ]]; then
			printf 'host %s %s 127.0.0.1/32 scram-sha-256 # fleet:%s\n' "$database" "$u" "$u"
			printf 'host all %s all reject # fleet:%s\n' "$u" "$u"
		fi
		grep -v " # fleet:$u\$" "$hba.fleet-backup" || true
	} > "$hba"
	echo "SELECT pg_reload_conf()" | pg_root -A -t >/dev/null
	local bad; bad=$(echo "SELECT count(*) FROM pg_hba_file_rules WHERE error IS NOT NULL" | pg_root -A -t)
	if [[ "$bad" != 0 ]]; then
		cp -p "$hba.fleet-backup" "$hba"; echo "SELECT pg_reload_conf()" | pg_root -A -t >/dev/null
		die "pg_hba.conf rules failed for $u; restored"
	fi
	rm -f "$hba.fleet-backup"
}

# pg-user <dbuser> <database> <tables> <level>: the password on stdin; a login role that reads whole tables (BYPASSRLS:
# row policies scope the application's people, not a grant), read-only by default, with exactly SELECT (read) or
# SELECT, INSERT, UPDATE, DELETE (write) on the tables of schema public, nothing else.
r_pg_user() {
	local u=$1 database=$2 tables=$3 level=$4
	want "$u" "$P_DBUSER" "database user"; want "$database" "$P_PGNAME" database; { pg_tables_valid "$tables" || die "bad tables: $tables"; }; want "$level" "$P_LEVEL" level
	local pw; pw=$(read_password)
	local privs="SELECT" ro=on t c; [[ "$level" == write ]] && { privs="SELECT, INSERT, UPDATE, DELETE"; ro=off; }
	pg_tables_split "$tables"
	local grants=""
	if [[ $PG_ALL == 1 ]]; then
		if [[ "$level" == write ]]; then
			# A view can reach restricted tables using its owner's privileges.
			grants="SELECT format('GRANT $privs ON TABLE public.%I TO $u', relname) FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'p') \\gexec"
			grants+=$'\n'"GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO $u;"
		else
			grants="GRANT SELECT ON ALL TABLES IN SCHEMA public TO $u;"
		fi
		for t in "${PG_EXCLUDE[@]+"${PG_EXCLUDE[@]}"}"; do grants+=$'\n'"REVOKE ALL ON TABLE public.\"$t\" FROM $u;"; done
		for c in "${PG_COLS[@]+"${PG_COLS[@]}"}"; do
			pg_col_split "$c"; t=$PGC_TABLE
			grants+=$'\n'"REVOKE ALL ON TABLE public.\"$t\" FROM $u;"
			local relation="attrelid = 'public.\"$t\"'::regclass"
			[[ "$level" == write ]] && relation+=" AND relkind IN ('r', 'p')"
			grants+=$'\n'"SELECT format('GRANT SELECT (%s) ON TABLE public.%I TO $u', string_agg(quote_ident(attname), ', ' ORDER BY attnum), '$t') FROM pg_attribute JOIN pg_class ON oid = attrelid WHERE $relation AND attnum > 0 AND NOT attisdropped AND attname NOT IN ($(pg_quote_list "${PGC_HIDE[@]+"${PGC_HIDE[@]}"}")) HAVING count(*) > 0 \\gexec"
			if [[ "$level" == write && ${#PGC_UPDATE[@]} -gt 0 ]]; then
				local cols="" x; for x in "${PGC_UPDATE[@]}"; do cols+="${cols:+, }\"$x\""; done
				grants+=$'\n'"SELECT 'GRANT UPDATE ($cols) ON TABLE public.\"$t\" TO $u' FROM pg_class WHERE oid = 'public.\"$t\"'::regclass AND relkind IN ('r', 'p') \\gexec"
			fi
		done
	else
		for t in "${PG_LIST[@]}"; do grants+=$'\n'"GRANT $privs ON TABLE public.\"$t\" TO $u;"; done
	fi
	pg_root <<SQL
SET password_encryption = 'scram-sha-256';
SELECT 'CREATE ROLE $u LOGIN' WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '$u') \gexec
ALTER ROLE $u WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT BYPASSRLS PASSWORD '$pw';
ALTER ROLE $u SET default_transaction_read_only = $ro;
ALTER ROLE $u SET statement_timeout = '$PG_TIMEOUT';
GRANT CONNECT ON DATABASE "$database" TO $u;
\connect "$database"
BEGIN;
REVOKE ALL ON ALL TABLES IN SCHEMA public FROM $u;
REVOKE ALL ON ALL SEQUENCES IN SCHEMA public FROM $u;
GRANT USAGE ON SCHEMA public TO $u;
$grants
COMMIT;
SQL
	pg_hba_set "$u" "$database"
	echo "ok pg-user $u"
}

# pg_list_sql <name>...: a SQL IN list of text literals ('' when empty); names already match P_PGNAME.
pg_list_sql() { pg_quote_list "$@"; }

# pg_pairs_sql: the hidden (table, column) pairs of PG_COLS as a VALUES list ('', '' when none).
pg_pairs_sql() {
	local out="" c x
	for c in "${PG_COLS[@]+"${PG_COLS[@]}"}"; do
		pg_col_split "$c"
		for x in "${PGC_HIDE[@]+"${PGC_HIDE[@]}"}"; do out+="${out:+, }('$PGC_TABLE', '$x')"; done
	done
	[[ -n "$out" ]] || out="('', '')"
	printf 'VALUES %s' "$out"
}

# pg_update_pairs_sql: the (table, column) pairs a by-column rule names for UPDATE, and pg_update_tables the tables
# whose rule names any (an empty update list leaves UPDATE as the application role has it).
pg_update_pairs_sql() {
	local out="" c x
	for c in "${PG_COLS[@]+"${PG_COLS[@]}"}"; do
		pg_col_split "$c"
		for x in "${PGC_UPDATE[@]+"${PGC_UPDATE[@]}"}"; do out+="${out:+, }('$PGC_TABLE', '$x')"; done
	done
	[[ -n "$out" ]] || out="('', '')"
	printf 'VALUES %s' "$out"
}
pg_update_tables() {
	local out=() c
	for c in "${PG_COLS[@]+"${PG_COLS[@]}"}"; do pg_col_split "$c"; (( ${#PGC_UPDATE[@]} > 0 )) && out+=("$PGC_TABLE"); done
	pg_quote_list "${out[@]+"${out[@]}"}"
}
pg_col_tables() {
	local out=() c
	for c in "${PG_COLS[@]+"${PG_COLS[@]}"}"; do pg_col_split "$c"; out+=("$PGC_TABLE"); done
	pg_quote_list "${out[@]+"${out[@]}"}"
}

# The same Closed set is used by mirroring, the effective privilege probe and denied writes.
pg_closed_cte() {
	local excl cols hidden
	excl=$(pg_list_sql "${PG_EXCLUDE[@]+"${PG_EXCLUDE[@]}"}"); cols=$(pg_col_tables); hidden=$(pg_pairs_sql)
	cat <<SQL
WITH RECURSIVE hidden(relname, attname) AS ($hidden), closed(oid) AS (
	SELECT c.oid FROM pg_class c WHERE c.relnamespace = 'public'::regnamespace AND c.relname::text IN ($excl)
	UNION
	SELECT i.inhrelid FROM pg_inherits i JOIN pg_class p ON p.oid = i.inhparent
	WHERE p.relnamespace = 'public'::regnamespace AND p.relname::text IN ($cols)
	UNION
	SELECT r.ev_class FROM pg_depend d JOIN pg_rewrite r ON d.classid = 'pg_rewrite'::regclass AND d.objid = r.oid
		JOIN pg_class t ON d.refclassid = 'pg_class'::regclass AND t.oid = d.refobjid
		JOIN pg_attribute a ON a.attrelid = t.oid
		JOIN hidden h ON (h.relname, h.attname) = (t.relname::text, a.attname::text)
	WHERE t.relnamespace = 'public'::regnamespace AND r.ev_class <> t.oid AND (
		d.refobjsubid = a.attnum
		-- PostgreSQL records a whole-row read as bitmap member 7, even alongside column reads.
		-- Pair the relation with the next permission field at the same node depth. Before PG16
		-- a TABLESAMPLE argument can contain a nested query before the range entry's bitmap.
		OR EXISTS (
			WITH tokens AS (
				SELECT value[1] AS token, ord
				FROM regexp_matches(r.ev_action::text, '(' || repeat(chr(92), 2) ||
					'.|[{}]|:relid [0-9]+|:selectedCols [(]b( [0-9]+)*[)])', 'g')
					WITH ORDINALITY AS part(value, ord)
			), scoped AS (
				SELECT token, ord, sum(CASE token WHEN '{' THEN 1 WHEN '}' THEN -1 ELSE 0 END)
					OVER (ORDER BY ord ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING) AS depth
				FROM tokens
			)
			SELECT FROM (
				SELECT token, lead(token) OVER (PARTITION BY depth ORDER BY ord) AS permissions
				FROM scoped WHERE token <> '{' AND left(token, 1) <> chr(92)
			) relation_permissions
			WHERE token = ':relid ' || t.oid
				AND permissions ~ '^:selectedCols [(]b( [0-9]+)* 7( [0-9]+)*[)]$'
		)
	)
	UNION
	SELECT y.oid FROM closed x CROSS JOIN LATERAL (
		SELECT i.inhrelid AS oid FROM pg_inherits i WHERE i.inhparent = x.oid
		UNION ALL
		SELECT r.ev_class FROM pg_depend d JOIN pg_rewrite r ON d.classid = 'pg_rewrite'::regclass AND d.objid = r.oid
		WHERE d.refclassid = 'pg_class'::regclass AND d.refobjid = x.oid AND r.ev_class <> x.oid
		UNION ALL
		SELECT c.oid FROM pg_depend d JOIN pg_class c ON d.classid = 'pg_class'::regclass AND c.oid = d.objid
		WHERE d.refclassid = 'pg_class'::regclass AND d.refobjid = x.oid AND d.deptype IN ('a', 'i') AND c.relkind = 'S'
	) y
)
SQL
}

# Effective privileges on Closed objects, including grants inherited from PUBLIC or another role.
pg_closed_privilege_query() {
	local role=$1 closed=$2 hidden=$3
	cat <<SQL
SELECT c.oid::regclass::text AS object FROM $closed x JOIN pg_class c ON c.oid = x.oid
WHERE CASE
	WHEN c.relkind = 'S' THEN has_sequence_privilege($role, c.oid, 'USAGE, SELECT, UPDATE')
	WHEN c.relkind IN ('r', 'p', 'v', 'm', 'f') THEN
		has_table_privilege($role, c.oid, 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER')
		OR has_any_column_privilege($role, c.oid, 'SELECT, INSERT, UPDATE, REFERENCES')
	ELSE false END
UNION ALL
SELECT c.oid::regclass::text || '.' || quote_ident(a.attname)
FROM $hidden JOIN pg_class c ON c.relnamespace = 'public'::regnamespace AND c.relname::text = h.relname
	JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname::text = h.attname AND a.attnum > 0 AND NOT a.attisdropped
WHERE has_column_privilege($role, c.oid, a.attnum, 'SELECT, INSERT, UPDATE, REFERENCES')
SQL
}

# pg-group <group> <database> <approle> <rules> <level> [existing-member]: the group role holds the
# mirror of the application role's privileges in schema public, minus Closed (docs/designs/fleet-project-access.md
# #mirror-of-the-application-role): the -name tables, their sequences, views that read them or a hidden column, and the
# !col columns of %name rules. Only the differences are applied; each is printed as a drift line. The group is a member
# of no role, and the application role must be neither a superuser nor the database owner (or a member of it).
r_pg_group() {
	local g=$1 database=$2 app=$3 rules=$4 level=$5 member=${6:-}
	want "$g" "$P_DBUSER" "group role"; want "$database" "$P_PGNAME" database; want "$app" "$P_PGNAME" "application role"; want "$level" "$P_LEVEL" level
	[[ -z "$member" ]] || want "$member" "$P_DBUSER" "existing member"
	{ pg_tables_valid "$rules" && [[ "$rules" == '*' || "$rules" == '*,'* ]]; } || die "bad rules: $rules"
	[[ "$app" != fleet_* && "$app" != pg_* && "$app" != postgres && "$app" != public ]] || die "bad application role: $app"
	pg_tables_split "$rules"
	local excl cols hidden closed_sql public_check upd_tables upd_pairs tprivs cprivs
	excl=$(pg_list_sql "${PG_EXCLUDE[@]+"${PG_EXCLUDE[@]}"}"); cols=$(pg_col_tables); hidden=$(pg_pairs_sql)
	closed_sql=$(pg_closed_cte)
	public_check=$(pg_closed_privilege_query '0::oid' fleet_closed "($hidden) AS h(relname, attname)")
	upd_tables=$(pg_update_tables); upd_pairs=$(pg_update_pairs_sql)
	tprivs="'SELECT'"; cprivs="'SELECT'"
	[[ "$level" == write ]] && { tprivs="'SELECT', 'INSERT', 'UPDATE', 'DELETE'"; cprivs="'SELECT', 'INSERT', 'UPDATE'"; }
	local writes=false; [[ "$level" == write ]] && writes=true
	local note="fleet group: $database $level mirror of $app"
	pg_root -A -t <<SQL
\\connect "$database"
SET client_min_messages = warning;
BEGIN;
SET LOCAL search_path = pg_catalog;
-- One mirror or revoke of a group at a time.
SELECT pg_advisory_xact_lock(hashtext('fleet-group:$g'));
-- A new group has no drift: its first copy is the recipe itself.
CREATE TEMP TABLE fleet_state ON COMMIT DROP AS SELECT NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '$g') AS new;
DO \$fleet\$
DECLARE app oid; own oid; note text;
BEGIN
	IF '$member' <> '' AND NOT EXISTS (
		SELECT FROM pg_auth_members m JOIN pg_roles u ON u.oid = m.member JOIN pg_roles g ON g.oid = m.roleid
		WHERE u.rolname = '$member' AND g.rolname = '$g'
	) THEN RAISE EXCEPTION 'login $member no longer belongs to group $g'; END IF;
	SELECT oid INTO app FROM pg_roles WHERE rolname = '$app';
	IF app IS NULL THEN RAISE EXCEPTION 'application role $app does not exist'; END IF;
	IF (SELECT rolsuper FROM pg_roles WHERE oid = app) THEN RAISE EXCEPTION 'application role $app is a superuser'; END IF;
	SELECT datdba INTO own FROM pg_database WHERE datname = current_database();
	IF app = own OR pg_has_role(app, own, 'MEMBER') THEN RAISE EXCEPTION 'application role $app is the owner of $database or a member of it'; END IF;
	IF EXISTS (SELECT FROM pg_roles WHERE rolname = '$g') THEN
		note := shobj_description((SELECT oid FROM pg_roles WHERE rolname = '$g'), 'pg_authid');
		IF note IS DISTINCT FROM '$note' THEN RAISE EXCEPTION 'role $g exists and is not this group (%)', coalesce(note, 'no comment'); END IF;
	ELSE
		CREATE ROLE $g NOLOGIN;
	END IF;
END
\$fleet\$;
ALTER ROLE $g WITH NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS NOINHERIT;
COMMENT ON ROLE $g IS '$note';
SELECT 'drift revoke membership in ' || quote_ident(r.rolname) FROM pg_auth_members m JOIN pg_roles r ON r.oid = m.roleid WHERE m.member = '$g'::regrole;
SELECT format('REVOKE %I FROM %I', r.rolname, '$g') FROM pg_auth_members m JOIN pg_roles r ON r.oid = m.roleid WHERE m.member = '$g'::regrole \\gexec
CREATE TEMP TABLE fleet_closed ON COMMIT DROP AS $closed_sql SELECT oid FROM closed;
DO \$fleet\$
DECLARE exposed text;
BEGIN
	SELECT object INTO exposed FROM ($public_check) exposed_objects LIMIT 1;
	IF exposed IS NOT NULL THEN RAISE EXCEPTION 'Closed object % is accessible through PUBLIC', exposed; END IF;
END
\$fleet\$;
-- What the group should hold: the application role's privileges that PUBLIC does not already give, minus Closed.
CREATE TEMP TABLE fleet_want (kind text, obj oid, col name, priv text) ON COMMIT DROP;
INSERT INTO fleet_want SELECT 'n', 'public'::regnamespace, NULL, 'USAGE'
	WHERE has_schema_privilege('$app', 'public', 'USAGE') AND NOT has_schema_privilege('public', 'public', 'USAGE');
INSERT INTO fleet_want SELECT 't', c.oid, NULL, p FROM pg_class c CROSS JOIN unnest(ARRAY[$tprivs]) p
	WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v', 'm', 'f') AND c.oid NOT IN (SELECT oid FROM fleet_closed)
		AND (c.relname::text NOT IN ($cols) OR p = 'DELETE')
		AND has_table_privilege('$app', c.oid, p) AND NOT has_table_privilege('public', c.oid, p);
INSERT INTO fleet_want SELECT 'c', c.oid, a.attname, p FROM pg_class c
	JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped CROSS JOIN unnest(ARRAY[$cprivs]) p
	WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v', 'm', 'f') AND c.oid NOT IN (SELECT oid FROM fleet_closed)
		AND (c.relname::text IN ($cols) OR NOT has_table_privilege('$app', c.oid, p))
		AND (c.relname::text, a.attname::text) NOT IN ($hidden)
		AND (p <> 'UPDATE' OR c.relname::text NOT IN ($upd_tables) OR (c.relname::text, a.attname::text) IN ($upd_pairs))
		AND has_column_privilege('$app', c.oid, a.attnum, p) AND NOT has_column_privilege('public', c.oid, a.attnum, p);
INSERT INTO fleet_want SELECT 's', c.oid, NULL, p FROM pg_class c CROSS JOIN unnest(ARRAY['USAGE', 'SELECT', 'UPDATE']) p
	WHERE $writes AND c.relnamespace = 'public'::regnamespace AND c.relkind = 'S' AND c.relname::text NOT IN ($excl)
		AND c.oid NOT IN (SELECT oid FROM fleet_closed)
		AND has_sequence_privilege('$app', c.oid, p) AND NOT has_sequence_privilege('public', c.oid, p);
INSERT INTO fleet_want SELECT 'f', p.oid, NULL, 'EXECUTE' FROM pg_proc p
	WHERE $writes AND p.pronamespace = 'public'::regnamespace
		AND has_function_privilege('$app', p.oid, 'EXECUTE') AND NOT has_function_privilege('public', p.oid, 'EXECUTE');
-- What it holds now.
CREATE TEMP VIEW fleet_have AS
	SELECT 'n'::text AS kind, n.oid AS obj, NULL::name AS col, a.privilege_type::text AS priv FROM pg_namespace n, aclexplode(n.nspacl) a
		WHERE n.nspname = 'public' AND a.grantee = (SELECT oid FROM pg_roles WHERE rolname = '$g')
	UNION ALL SELECT CASE WHEN c.relkind = 'S' THEN 's' ELSE 't' END, c.oid, NULL, a.privilege_type FROM pg_class c, aclexplode(c.relacl) a
		WHERE c.relnamespace = 'public'::regnamespace AND a.grantee = (SELECT oid FROM pg_roles WHERE rolname = '$g')
	UNION ALL SELECT 'c', c.oid, at.attname, a.privilege_type FROM pg_class c JOIN pg_attribute at ON at.attrelid = c.oid AND at.attnum > 0, aclexplode(at.attacl) a
		WHERE c.relnamespace = 'public'::regnamespace AND a.grantee = (SELECT oid FROM pg_roles WHERE rolname = '$g')
	UNION ALL SELECT 'f', p.oid, NULL, a.privilege_type FROM pg_proc p, aclexplode(p.proacl) a
		WHERE p.pronamespace = 'public'::regnamespace AND a.grantee = (SELECT oid FROM pg_roles WHERE rolname = '$g');
CREATE TEMP VIEW fleet_object AS SELECT w.*, CASE w.kind WHEN 'n' THEN 'SCHEMA public' WHEN 't' THEN 'TABLE ' || w.obj::regclass
	WHEN 's' THEN 'SEQUENCE ' || w.obj::regclass WHEN 'c' THEN 'TABLE ' || w.obj::regclass ELSE 'ROUTINE ' || w.obj::regprocedure END AS target
	FROM (SELECT * FROM fleet_want UNION SELECT * FROM fleet_have) w;
-- Revokes first (a table-level revoke also takes its column privileges), then the grants against what is left.
CREATE TEMP TABLE fleet_revoke ON COMMIT DROP AS SELECT o.* FROM fleet_object o JOIN (SELECT * FROM fleet_have EXCEPT SELECT * FROM fleet_want) h
	ON (h.kind, h.obj, coalesce(h.col, ''), h.priv) = (o.kind, o.obj, coalesce(o.col, ''), o.priv);
SELECT 'drift revoke ' || priv || coalesce(' (' || quote_ident(col) || ')', '') || ' on ' || lower(split_part(target, ' ', 1)) || ' ' || substr(target, strpos(target, ' ') + 1)
	FROM fleet_revoke WHERE NOT (SELECT new FROM fleet_state) ORDER BY 1 LIMIT 50;
SELECT format('REVOKE %s%s ON %s FROM %I', priv, coalesce(' (' || quote_ident(col) || ')', ''), target, '$g') FROM fleet_revoke \\gexec
CREATE TEMP TABLE fleet_grant ON COMMIT DROP AS SELECT o.* FROM fleet_object o JOIN (SELECT * FROM fleet_want EXCEPT SELECT * FROM fleet_have) w
	ON (w.kind, w.obj, coalesce(w.col, ''), w.priv) = (o.kind, o.obj, coalesce(o.col, ''), o.priv);
SELECT 'drift grant ' || priv || coalesce(' (' || quote_ident(col) || ')', '') || ' on ' || lower(split_part(target, ' ', 1)) || ' ' || substr(target, strpos(target, ' ') + 1)
	FROM fleet_grant WHERE NOT (SELECT new FROM fleet_state) ORDER BY 1 LIMIT 50;
SELECT format('GRANT %s%s ON %s TO %I', priv, coalesce(' (' || quote_ident(col) || ')', ''), target, '$g') FROM fleet_grant \\gexec
SELECT format('mirror $g of $app: %s privileges, %s granted, %s revoked', (SELECT count(*) FROM fleet_want), (SELECT count(*) FROM fleet_grant), (SELECT count(*) FROM fleet_revoke));
DROP VIEW fleet_object; DROP VIEW fleet_have;
COMMIT;
SQL
	echo "ok pg-group $g"
}

# pg-member <dbuser> <database> <group> <level>: the password on stdin; the grant's login role (as pg-user, without
# table grants) is a member of its group role only and inherits its privileges; it holds no privilege of its own in
# schema public and is a member of no other role, so never of the application role or the owner.
r_pg_member() {
	local u=$1 database=$2 g=$3 level=$4
	want "$u" "$P_DBUSER" "database user"; want "$database" "$P_PGNAME" database; want "$g" "$P_DBUSER" "group role"; want "$level" "$P_LEVEL" level
	[[ "$u" != "$g" ]] || die "the login role cannot be its group"
	local pw; pw=$(read_password)
	local ro=on; [[ "$level" == write ]] && ro=off
	pg_root <<SQL
SET client_min_messages = warning;
SET password_encryption = 'scram-sha-256';
SELECT 'CREATE ROLE $u LOGIN' WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '$u') \\gexec
ALTER ROLE $u WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION INHERIT BYPASSRLS PASSWORD '$pw';
ALTER ROLE $u SET default_transaction_read_only = $ro;
ALTER ROLE $u SET statement_timeout = '$PG_TIMEOUT';
GRANT CONNECT ON DATABASE "$database" TO $u;
\\connect "$database"
BEGIN;
DO \$fleet\$ BEGIN
	IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '$g' AND NOT rolcanlogin) THEN RAISE EXCEPTION 'group role $g does not exist (run pg-group first)'; END IF;
END \$fleet\$;
REVOKE ALL ON ALL TABLES IN SCHEMA public FROM $u;
REVOKE ALL ON ALL SEQUENCES IN SCHEMA public FROM $u;
REVOKE ALL ON ALL ROUTINES IN SCHEMA public FROM $u;
REVOKE ALL ON SCHEMA public FROM $u;
SELECT format('REVOKE %I FROM %I', r.rolname, '$u') FROM pg_auth_members m JOIN pg_roles r ON r.oid = m.roleid WHERE m.member = '$u'::regrole AND r.rolname <> '$g' \\gexec
SELECT format('GRANT %I TO %I', '$g', '$u') || CASE WHEN current_setting('server_version_num')::int >= 160000 THEN ' WITH INHERIT TRUE, SET FALSE' ELSE '' END \\gexec
DO \$fleet\$ BEGIN
	IF EXISTS (SELECT FROM pg_auth_members m JOIN pg_roles r ON r.oid = m.roleid WHERE m.member = '$u'::regrole AND r.rolname <> '$g')
		OR pg_has_role('$u', (SELECT datdba FROM pg_database WHERE datname = current_database()), 'MEMBER') THEN
		RAISE EXCEPTION '$u would be a member of a role other than $g';
	END IF;
END \$fleet\$;
COMMIT;
SQL
	pg_hba_set "$u" "$database"
	echo "ok pg-member $u of $g"
}

# pg-closed <database> <rules> <hex-name>: classify a refused relation without changing grants.
r_pg_closed() {
	local database=$1 rules=$2 name=$3 closed_sql
	want "$database" "$P_PGNAME" database
	want "$name" '^([a-f0-9]{2}){1,63}$' "hex object name"
	{ pg_tables_valid "$rules" && [[ "$rules" == '*' || "$rules" == '*,'* ]]; } || die "bad rules: $rules"
	pg_tables_split "$rules"
	closed_sql=$(pg_closed_cte)
	pg_root -A -t <<SQL
\\connect "$database"
BEGIN READ ONLY;
SET LOCAL search_path = pg_catalog;
$closed_sql SELECT EXISTS (
	SELECT FROM closed x JOIN pg_class c ON c.oid = x.oid
	WHERE c.relnamespace = 'public'::regnamespace AND c.relname::text = convert_from(decode('$name', 'hex'), 'UTF8')
);
ROLLBACK;
SQL
}

# probe-pg <dbuser> <database> <tables> <level> [group]: as the user over 127.0.0.1: reading the first granted table
# works; for read, an insert of no rows in a read-write transaction is refused by privilege; for write, the probe
# updates one row with an enabled unconditional UPDATE trigger and rolls the transaction back. With no suitable
# row, it checks DML privileges and records that trigger execution is unverified. A mirrored login must inherit
# its group, have no effective privileges on Closed, and report direct grants as drift.
r_probe_pg() {
	local u=$1 database=$2 tables=$3 level=$4 g=${5:-}
	want "$u" "$P_DBUSER" "database user"; want "$database" "$P_PGNAME" database; { pg_tables_valid "$tables" || die "bad tables: $tables"; }; want "$level" "$P_LEVEL" level
	[[ -z "$g" ]] || want "$g" "$P_DBUSER" "group role"
	local pw; pw=$(read_password)
	PROBE_PASS=$(mktemp); chmod 0600 "$PROBE_PASS"; PROBE_ERR=$(mktemp)
	trap 'rm -f "$PROBE_PASS" "$PROBE_ERR"' RETURN
	printf '127.0.0.1:5432:%s:%s:%s\n' "$database" "$u" "$pw" > "$PROBE_PASS"
	as_user() { (cd / && PGPASSFILE="$PROBE_PASS" psql -X -q -A -t -v ON_ERROR_STOP=1 -h 127.0.0.1 -p 5432 -U "$u" -d "$database" -w "$@"); }
	pg_tables_split "$tables"
	local table t c x partitioned wt="" wrote=0 out verified
	if [[ -n "$g" ]]; then
		[[ "$(echo "SELECT pg_has_role(current_user, '$g', 'USAGE')" | as_user)" == t ]] || die "probe: $u is not a member of $g"
		echo "member of $g"
		local exposed
		exposed=$(printf '%s SELECT object FROM (%s) exposed LIMIT 1;\n' "$(pg_closed_cte)" \
			"$(pg_closed_privilege_query 'current_user' closed 'hidden h')" | as_user) || die "probe: cannot check effective Closed privileges"
		[[ -z "$exposed" ]] || die "probe: $u has privileges on Closed object $exposed"
	fi
	if [[ $PG_ALL == 1 ]]; then
		table=$(echo "SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p') AND has_any_column_privilege(c.oid, 'SELECT') ORDER BY 1 LIMIT 1" | as_user) \
			|| die "probe: $u cannot log in to $database"
		[[ -n "$table" ]] || die "probe: $u sees no table in $database"
	else
		table=${PG_LIST[0]}
	fi
	want "$table" "$P_PGNAME" table
	echo "SELECT 1 FROM public.\"$table\" LIMIT 1" | as_user >/dev/null || die "probe: $u cannot read $database.$table"
	echo "read ok $database.$table"
	if [[ "$level" == write ]]; then
		# A positioned update needs SELECT and UPDATE only on the probed column. The cursor locks exactly one row.
		local cands
		cands=$(as_user <<'Q'
SELECT relname || ' ' || attname || ' ' || partitioned FROM (
	SELECT DISTINCT ON (c.relname) c.relname, a.attname, (c.relkind = 'p') AS partitioned
	FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped AND a.attgenerated = '' AND a.attidentity <> 'a'
	JOIN pg_trigger t ON t.tgrelid = c.oid AND NOT t.tgisinternal AND t.tgtype & 17 = 17 AND t.tgqual IS NULL
		AND NOT t.tgdeferrable AND (t.tgenabled = 'A' OR
			t.tgenabled = CASE WHEN current_setting('session_replication_role') = 'replica' THEN 'R' ELSE 'O' END)
		AND (cardinality(t.tgattr::int2[]) = 0 OR a.attnum = ANY (t.tgattr::int2[]))
	WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p') AND c.relname ~ '^[a-z_][a-z0-9_]*$' AND a.attname ~ '^[a-z_][a-z0-9_]*$'
		AND has_column_privilege(c.oid, a.attnum, 'SELECT') AND has_column_privilege(c.oid, a.attnum, 'UPDATE')
	ORDER BY c.relname, a.attnum
) x ORDER BY relname LIMIT 20
Q
) || die "probe: $u cannot list its tables"
		while read -r t c partitioned; do
			[[ -n "$t" ]] || continue
			want "$t" "$P_PGNAME" table; want "$c" "$P_PGNAME" column
			out=$(as_user -v tbl="$t" -v col="$c" -v partitioned="$partitioned" 2>"$PROBE_ERR" <<'Q'
BEGIN READ WRITE;
SET LOCAL lock_timeout = '2s';
\if :partitioned
DECLARE fleet_probe CURSOR FOR SELECT true FROM public.:"tbl" LIMIT 1 FOR UPDATE SKIP LOCKED;
\else
DECLARE fleet_probe CURSOR FOR SELECT true FROM ONLY public.:"tbl" LIMIT 1 FOR UPDATE SKIP LOCKED;
\endif
\o /dev/null
FETCH 1 FROM fleet_probe;
\o
\if :ROW_COUNT
EXPLAIN (ANALYZE, FORMAT JSON, COSTS OFF, TIMING OFF, SUMMARY OFF)
UPDATE public.:"tbl" SET :"col" = :"col" WHERE CURRENT OF fleet_probe RETURNING 1;
\endif
ROLLBACK;
Q
) || die "probe: $u cannot update $database.$t through its triggers: $(grep -m1 'ERROR' "$PROBE_ERR" || head -1 "$PROBE_ERR")"
			[[ -n "$out" ]] || continue
			verified=$(as_user -v plan="$out" -v tbl="$t" <<'Q'
WITH RECURSIVE targets(oid) AS (
	SELECT format('public.%I', :'tbl')::regclass::oid
	UNION ALL
	SELECT i.inhrelid FROM targets p JOIN pg_inherits i ON i.inhparent = p.oid
)
SELECT (p->'Plan'->>'Actual Rows')::numeric = 1 AND EXISTS (
	SELECT FROM jsonb_array_elements(p->'Triggers') fired
	JOIN pg_class c ON c.relname::text = fired->>'Relation'
	JOIN targets target ON target.oid = c.oid
	JOIN pg_trigger t ON t.tgrelid = c.oid AND t.tgname::text = fired->>'Trigger Name'
	WHERE NOT t.tgisinternal AND t.tgtype & 17 = 17 AND (fired->>'Calls')::int > 0
) FROM (SELECT (:'plan'::jsonb)->0 AS p) EXPLAIN_RESULT;
Q
) || die "probe: cannot verify that the update fired a row trigger on $database.$t"
			if [[ "$verified" == t ]]; then
				wrote=1
				echo "write ok $database.$t (one row updated, its triggers ran, rolled back)"
				break
			fi
		done <<< "$cands"
		if [[ $wrote == 0 ]]; then
			# Plan an authorized DML statement when no row trigger can be proved.
			wt=$(as_user <<'Q'
SELECT CASE
	WHEN has_table_privilege(c.oid, 'DELETE') THEN format('DELETE FROM public.%I WHERE false', c.relname)
	WHEN a.attnum IS NULL THEN format('INSERT INTO public.%I DEFAULT VALUES', c.relname)
	WHEN has_column_privilege(c.oid, a.attnum, 'UPDATE') THEN format('UPDATE public.%I SET %I = DEFAULT WHERE false', c.relname, a.attname)
	ELSE format('INSERT INTO public.%I (%I) VALUES (DEFAULT)', c.relname, a.attname)
END
FROM pg_class c LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p')
	AND (has_table_privilege(c.oid, 'DELETE, INSERT') OR has_column_privilege(c.oid, a.attnum, 'INSERT, UPDATE'))
ORDER BY c.relname, a.attnum LIMIT 1
Q
) || die "probe: $u cannot list its write privileges"
			if [[ -n "$wt" ]]; then
				printf 'EXPLAIN (COSTS OFF) %s;\n' "$wt" | as_user >/dev/null || die "probe: $u cannot plan an authorized write in $database"
				wrote=1
				echo "write privilege ok $database (trigger execution unverified)"
			fi
		fi
	fi
	for c in "${PG_COLS[@]+"${PG_COLS[@]}"}"; do
		pg_col_split "$c"
		if [[ "$level" == write && $wrote == 0 && ${#PGC_UPDATE[@]} -gt 0 ]]; then
			printf 'BEGIN READ WRITE;\nUPDATE public."%s" SET "%s" = DEFAULT WHERE false;\nROLLBACK;\n' "$PGC_TABLE" "${PGC_UPDATE[0]}" | as_user >/dev/null || die "probe: $u cannot update $database.$PGC_TABLE"
			wrote=1
			echo "write ok $database.$PGC_TABLE"
		fi
		for x in "${PGC_HIDE[@]+"${PGC_HIDE[@]}"}"; do
			if echo "SELECT \"$x\" FROM public.\"$PGC_TABLE\" LIMIT 1" | as_user >/dev/null 2>&1; then die "probe: $u may read hidden $database.$PGC_TABLE.$x"; fi
			echo "hidden refused $database.$PGC_TABLE.$x"
		done
		if [[ -z "$g" ]]; then
			if printf 'BEGIN READ WRITE;\nDELETE FROM public."%s" WHERE false;\nROLLBACK;\n' "$PGC_TABLE" | as_user >/dev/null 2>&1; then
				die "probe: $u may delete from $database.$PGC_TABLE"
			fi
			echo "by column $database.$PGC_TABLE"
		fi
	done
	if [[ "$level" == write && $wrote == 0 ]]; then die "probe: $u may write no table in $database"; fi
	if [[ "$level" == read ]]; then
		if printf 'BEGIN READ WRITE;\nINSERT INTO public."%s" SELECT * FROM public."%s" WHERE false;\nROLLBACK;\n' "$table" "$table" | as_user 2>/dev/null; then
			die "probe: $u may write $database.$table"
		fi
		echo "write refused $database.$table"
	fi
	for t in "${PG_EXCLUDE[@]+"${PG_EXCLUDE[@]}"}"; do
		if echo "SELECT 1 FROM public.\"$t\" LIMIT 1" | as_user >/dev/null 2>&1; then die "probe: $u may read excluded $database.$t"; fi
		echo "excluded refused $database.$t"
	done
	if [[ -n "$g" ]]; then
		# Privileges of the login role itself: no recipe makes them with a group (a hand grant, for example).
		as_user -v group="$g" <<'Q' || die "probe: $u cannot read its own privileges"
SELECT 'drift direct ' || a.privilege_type || ' on ' || c.oid::regclass FROM pg_class c, aclexplode(c.relacl) a
	WHERE c.relnamespace = 'public'::regnamespace AND a.grantee = current_user::regrole
UNION ALL SELECT 'drift direct ' || a.privilege_type || ' on ' || p.oid::regprocedure FROM pg_proc p, aclexplode(p.proacl) a
	WHERE p.pronamespace = 'public'::regnamespace AND a.grantee = current_user::regrole
UNION ALL SELECT 'drift direct ' || a.privilege_type || ' (' || quote_ident(at.attname) || ') on ' || c.oid::regclass FROM pg_class c
	JOIN pg_attribute at ON at.attrelid = c.oid AND at.attnum > 0, aclexplode(at.attacl) a
	WHERE c.relnamespace = 'public'::regnamespace AND a.grantee = current_user::regrole
UNION ALL SELECT 'drift direct ' || a.privilege_type || ' on schema ' || n.nspname FROM pg_namespace n, aclexplode(n.nspacl) a
	WHERE n.nspname = 'public' AND a.grantee = current_user::regrole
UNION ALL SELECT 'drift member of ' || m.roleid::regrole FROM pg_auth_members m
	WHERE m.member = current_user::regrole AND m.roleid <> (SELECT oid FROM pg_roles WHERE rolname = :'group')
UNION ALL SELECT 'drift default privileges of ' || d.defaclrole::regrole || ' give ' || a.privilege_type FROM pg_default_acl d, aclexplode(d.defaclacl) a
	WHERE a.grantee = current_user::regrole
LIMIT 20
Q
	fi
	as_user <<'Q' || die "probe: $u cannot list its functions"
SELECT 'warn SECURITY DEFINER function ' || p.oid::regprocedure || ' is executable' FROM pg_proc p
	WHERE p.pronamespace = 'public'::regnamespace AND p.prosecdef AND has_function_privilege(p.oid, 'EXECUTE')
UNION ALL SELECT 'warn readable table ' || c.relname || ' looks like a secret' FROM pg_class c
	WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v', 'm') AND c.relname ~ '(token|session|oauth|password|secret)'
		AND has_any_column_privilege(c.oid, 'SELECT')
UNION ALL SELECT 'warn readable column ' || c.relname || '.' || a.attname || ' looks like a secret' FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0
	WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p') AND a.attname ~ '(password|secret)' AND has_column_privilege(c.oid, a.attnum, 'SELECT')
LIMIT 20
Q
	echo "ok probe-pg $u"
}

# revoke-pg <dbuser> <database> [group]: ends the user's sessions, drops its privileges and role (which ends its group
# membership), removes its pg_hba.conf lines; a group left without members loses its privileges and is dropped.
r_revoke_pg() {
	local u=$1 database=$2 g=${3:-}
	want "$u" "$P_DBUSER" "database user"; want "$database" "$P_PGNAME" database
	[[ -z "$g" ]] || want "$g" "$P_DBUSER" "group role"
	if [[ -n "$(echo "SELECT 1 FROM pg_roles WHERE rolname = '$u'" | pg_root -A -t)" ]]; then
		pg_root -A -t >/dev/null <<SQL
SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = '$u';
\\connect "$database"
DROP OWNED BY $u;
DROP ROLE $u;
SQL
	fi
	pg_hba_set "$u" -
	if [[ -n "$g" && -n "$(echo "SELECT 1 FROM pg_roles WHERE rolname = '$g' AND NOT rolcanlogin" | pg_root -A -t)" ]]; then
		# Under the group's lock, so a mirror never runs between the count and the drop.
		pg_root -A -t <<SQL
\\connect "$database"
BEGIN;
SELECT pg_advisory_xact_lock(hashtext('fleet-group:$g'));
SELECT CASE WHEN count(*) = 0 THEN 'DROP OWNED BY $g' END FROM pg_auth_members WHERE roleid = '$g'::regrole \\gexec
SELECT CASE WHEN count(*) = 0 THEN 'DROP ROLE $g' END FROM pg_auth_members WHERE roleid = '$g'::regrole \\gexec
SELECT CASE WHEN count(*) = 0 THEN 'group $g dropped (no member left)' ELSE 'group $g kept (' || count(*) || ' members)' END
	FROM pg_auth_members WHERE roleid = (SELECT oid FROM pg_roles WHERE rolname = '$g');
COMMIT;
SQL
	fi
	echo "ok revoke-pg $u"
}

r_revoke_mysql() {
	local u=$1
	want "$u" "$P_DBUSER" "database user"
	mysql_root -e "DROP USER IF EXISTS '$u'@'127.0.0.1'; DROP USER IF EXISTS '$u'@'localhost';"
	echo "ok revoke-mysql $u"
}

# probe-mysql <dbuser> <database> <table|*> <level>: reading works; for read, an insert of no rows is refused (it
# inserts nothing even when allowed, so a wrong grant changes no data).
r_probe_mysql() {
	local u=$1 database=$2 table=$3 level=$4
	want "$u" "$P_DBUSER" "database user"; want "$database" "$P_NAME" database; want "$table" "$P_TABLES" table; want "$level" "$P_LEVEL" level
	local pw; pw=$(read_password)
	local cnf; cnf=$(mktemp); chmod 0600 "$cnf"
	trap 'rm -f "$cnf"' RETURN
	printf '[client]\nuser=%s\npassword=%s\nhost=127.0.0.1\n' "$u" "$pw" > "$cnf"
	if [[ "$table" == "*" ]]; then
		table=$(mysql --defaults-extra-file="$cnf" -N -B -e "SHOW TABLES FROM $(sql_ident "$database")" | head -1)
		[[ -n "$table" ]] || die "probe: $u sees no table in $database"
	fi
	want "$table" "$P_NAME" table
	mysql --defaults-extra-file="$cnf" -N -B -e "SELECT 1 FROM $(sql_ident "$database").$(sql_ident "$table") LIMIT 1" >/dev/null \
		|| die "probe: $u cannot read $database.$table"
	echo "read ok $database.$table"
	if [[ "$level" == read ]]; then
		if mysql --defaults-extra-file="$cnf" -e "INSERT INTO $(sql_ident "$database").$(sql_ident "$table") SELECT * FROM $(sql_ident "$database").$(sql_ident "$table") WHERE 1=0" 2>/dev/null; then
			die "probe: $u may write $database.$table"
		fi
		echo "write refused $database.$table"
	fi
	echo "ok probe-mysql $u"
}

# probe-files <user> <ro|rw>:<path>: the user reads a file under its chroot copy of path; for ro, creating one fails.
r_probe_files() {
	local user=$1 item=$2
	want "$user" "$P_USER" user; want "$item" "$P_PATHS" path
	local mode=${item%%:*} src=${item#*:}
	local dst; dst="$ROOTS/$user/$(basename "$src")"
	mountpoint -q "$dst" || die "probe: $dst is not mounted"
	runuser -u "$user" -- ls "$dst" >/dev/null || die "probe: $user cannot list $dst"
	local f; f=$(runuser -u "$user" -- find "$dst" -maxdepth 3 -type f -readable -print -quit 2>/dev/null || true)
	if [[ -n "$f" ]]; then runuser -u "$user" -- head -c 1 "$f" >/dev/null || die "probe: $user cannot read $f"; echo "read ok ${f#$dst/}"; else echo "read ok (no file yet)"; fi
	if [[ "$mode" == ro ]]; then
		if runuser -u "$user" -- touch "$dst/.fleet-probe" 2>/dev/null; then rm -f "$dst/.fleet-probe"; die "probe: $user may write $dst"; fi
		echo "write refused $dst"
	fi
	echo "ok probe-files $user"
}

# jump-allow <label> <key> <host:port>: on a jump server, the key may only forward to host:port as fleet-jump.
r_jump_allow() {
	local label=$1 key=$2 target=$3
	want "$label" "$P_LABEL" label; want "$key" "$P_KEY" key; want "$target" "$P_TARGET" target
	id -u fleet-jump >/dev/null 2>&1 || useradd --system --no-create-home --home-dir / --shell /usr/sbin/nologin fleet-jump
	mkdir -p "$KEYS"; touch "$KEYS/fleet-jump"; chmod 0644 "$KEYS/fleet-jump"
	sed -i "/ fleet:$label\$/d" "$KEYS/fleet-jump"
	echo "restrict,port-forwarding,permitopen=\"$target\" ssh-ed25519 $key fleet:$label" >> "$KEYS/fleet-jump"
	if [[ ! -f /etc/ssh/sshd_config.d/fleet-jump.conf ]]; then
		cat > /etc/ssh/sshd_config.d/fleet-jump.conf <<EOF
# fleet-provision $FLEET_PROVISION_VERSION: forwarding only, for the servers behind this one
Match User fleet-jump
	AuthorizedKeysFile $KEYS/%u
	AllowTcpForwarding local
	ForceCommand /usr/sbin/nologin
	PermitTTY no
	X11Forwarding no
	AllowAgentForwarding no
	PasswordAuthentication no
EOF
		reload_sshd || { rm -f /etc/ssh/sshd_config.d/fleet-jump.conf; reload_sshd; die "sshd refused the fleet-jump configuration"; }
	fi
	echo "ok jump-allow $label"
}

r_jump_deny() {
	local label=$1
	want "$label" "$P_LABEL" label
	[[ -f "$KEYS/fleet-jump" ]] && sed -i "/ fleet:$label\$/d" "$KEYS/fleet-jump"
	echo "ok jump-deny $label"
}

# self-update <sha256>: the provisioner key authorizes the replacement; the digest checks the received bytes.
r_self_update() (
	local digest=$1 candidate actual next installed lock
	want "$digest" '^[0-9a-f]{64}$' sha256
	candidate=$(mktemp "${SELF}.XXXXXX")
	trap 'rm -f -- "$candidate"' EXIT
	cat > "$candidate"
	actual=$(sha256sum < "$candidate")
	[[ "${actual%% *}" == "$digest" ]] || die "self-update digest mismatch"
	[[ $(head -n 1 "$candidate") == '#!/bin/bash' ]] || die "self-update requires the fleet-provision Bash script"
	bash -n "$candidate" || die "self-update script failed syntax check"
	next=$(sed -n 's/^FLEET_PROVISION_VERSION=//p' "$candidate")
	[[ "$next" =~ ^[1-9][0-9]{0,8}$ ]] || die "self-update script has no valid version"
	(( next > FLEET_PROVISION_VERSION )) || die "self-update requires a newer version"

	# Lock the containing directory, which keeps its inode when the script is replaced.
	exec {lock}<"${SELF%/*}"
	flock -x "$lock"
	installed=$(sed -n 's/^FLEET_PROVISION_VERSION=//p' "$SELF")
	[[ "$installed" =~ ^[1-9][0-9]{0,8}$ ]] || die "installed script has no valid version"
	(( next > installed )) || die "self-update requires a newer installed version"
	chmod 0755 "$candidate"
	mv -fT -- "$candidate" "$SELF"
	echo "ok self-update $next"
)

# install <key>: run by the owner as root (the enrollment command): the provisioner's key may run only this script.
install_self() {
	local key=$1
	want "$key" "$P_KEY" key
	[[ "$(id -u)" == 0 ]] || die "install runs as root"
	mkdir -p /root/.ssh; chmod 0700 /root/.ssh; touch /root/.ssh/authorized_keys; chmod 0600 /root/.ssh/authorized_keys
	sed -i '/ fleet-provisioner$/d' /root/.ssh/authorized_keys
	echo "restrict,command=\"$SELF\" ssh-ed25519 $key fleet-provisioner" >> /root/.ssh/authorized_keys
	local prl; prl=$(sshd -T 2>/dev/null | awk '$1=="permitrootlogin"{print $2}')
	if [[ "$prl" == no ]]; then
		echo "warning: sshd has PermitRootLogin no; the provisioner key cannot log in until it allows forced-commands-only" >&2
	fi
	echo "fleet-provision $FLEET_PROVISION_VERSION installed; Fleet's provisioner may now run its recipes here"
}

self_test() {
	local ok=0 bad=0
	t() { if [[ "$2" =~ $3 ]]; then r=1; else r=0; fi; if [[ $r == "$1" ]]; then ok=$((ok+1)); else bad=$((bad+1)); echo "FAIL $2 ~ $3 want $1"; fi; }
	tp() { if pg_tables_valid "$2"; then r=1; else r=0; fi; if [[ $r == "$1" ]]; then ok=$((ok+1)); else bad=$((bad+1)); echo "FAIL tables $2 want $1"; fi; }
	t 1 fleet-dam "$P_USER"; t 0 root "$P_USER"; t 0 'fleet-dam;id' "$P_USER"; t 0 fleet-Dam "$P_USER"
	t 1 fleet_dam_a1b2c3 "$P_DBUSER"; t 0 "fleet_dam'" "$P_DBUSER"
	t 1 'models,releases' "$P_TABLES"; t 1 '*' "$P_TABLES"; t 0 'a b' "$P_TABLES"; t 0 'a;drop' "$P_TABLES"; t 0 'a`b' "$P_TABLES"
	t 1 'ro:/home/revilio/revilio.com/web/uploads' "$P_PATHS"; t 1 - "$P_PATHS"; t 0 'ro:/a b' "$P_PATHS"; t 0 '/a' "$P_PATHS"; t 0 'ro:/a;id' "$P_PATHS"
	t 1 '192.168.60.9:22' "$P_TARGET"; t 0 '192.168.60.9' "$P_TARGET"
	t 1 AbCd1234AbCd1234AbCd1234 "$P_PW"; t 0 "AbCd1234AbCd1234AbCd123'" "$P_PW"
	tp 1 '*'; tp 1 '*,-host,-run_token'; tp 1 'task,session'; tp 0 'task,-host'
	tp 0 '-host'; tp 0 'Task'; tp 0 'a"b'; tp 0 '*,-a;drop'; tp 0 '*,*'
	tp 1 '*,-sessions,%app_users:banned_until:!password_hash'; tp 0 '*,-sessions,=email_sends'; tp 0 'task,=host'
	tp 0 ''; tp 0 'a,'; tp 0 '*,%t:'; tp 0 '*,%t::a'; tp 0 '*,%app_users'; tp 0 "*,%app_users:a'b"; tp 0 '*,%app_users:!!a'; tp 0 '*,=A'
	t 1 fleet "$P_PGNAME"; t 0 'fleet"' "$P_PGNAME"; t 0 'Fleet' "$P_PGNAME"
	pg_tables_split '*,-host,-run_token'
	if [[ "$PG_ALL ${#PG_LIST[@]} ${PG_EXCLUDE[*]}" == "1 0 host run_token" ]]; then ok=$((ok+1)); else bad=$((bad+1)); echo "FAIL pg_tables_split"; fi
	pg_tables_split '*,-sessions,-auth_tokens,%app_users:banned_until:deleted_at:!password_hash'
	pg_col_split "${PG_COLS[0]}"
	if [[ "${PG_EXCLUDE[*]}|$PGC_TABLE|${PGC_UPDATE[*]}|${PGC_HIDE[*]}|$(pg_quote_list "${PGC_HIDE[@]}")" == "sessions auth_tokens|app_users|banned_until deleted_at|password_hash|'password_hash'" ]]; then ok=$((ok+1)); else bad=$((bad+1)); echo "FAIL pg rules split"; fi
	if [[ "$(pg_pairs_sql)|$(pg_update_tables)|$(pg_col_tables)" == "VALUES ('app_users', 'password_hash')|'app_users'|'app_users'" ]]; then ok=$((ok+1)); else bad=$((bad+1)); echo "FAIL pg mirror lists"; fi
	t 1 fleet_cs_cyprusbz_write "$P_DBUSER"
	echo "self-test: $ok ok, $bad failed"
	[[ $bad == 0 ]]
}

# --- dispatch ------------------------------------------------------------------------------------------------------

if [[ "${1:-}" == install ]]; then install_self "${2:-}"; exit; fi
if [[ "${1:-}" == --self-test ]]; then self_test; exit; fi
if [[ "${1:-}" == --check-tables ]]; then pg_tables_valid "${2:-}"; exit; fi
[[ -n "${SSH_ORIGINAL_COMMAND:-}" ]] || die "run through Fleet's provisioner key (or: install <key>, --self-test, --check-tables <tables>)"
read -ra cmd <<< "$SSH_ORIGINAL_COMMAND"
[[ ${#cmd[@]} -le 7 ]] || die "too many arguments"
case "${cmd[0]}" in
	version) r_version ;;
	self-update) [[ ${#cmd[@]} == 2 ]] || die "self-update <sha256>"; r_self_update "${cmd[1]}" ;;
	os-user) [[ ${#cmd[@]} == 4 ]] || die "os-user <user> <key> <paths>"; r_os_user "${cmd[1]}" "${cmd[2]}" "${cmd[3]}" ;;
	revoke-os-user) [[ ${#cmd[@]} == 2 ]] || die "revoke-os-user <user>"; r_revoke_os_user "${cmd[1]}" ;;
	mysql-user) [[ ${#cmd[@]} == 5 ]] || die "mysql-user <dbuser> <database> <tables> <level>"; r_mysql_user "${cmd[1]}" "${cmd[2]}" "${cmd[3]}" "${cmd[4]}" ;;
	mysql-databases) [[ ${#cmd[@]} == 1 ]] || die "mysql-databases"; r_mysql_databases ;;
	pg-databases) [[ ${#cmd[@]} == 1 ]] || die "pg-databases"; r_pg_databases ;;
	pg-user) [[ ${#cmd[@]} == 5 ]] || die "pg-user <dbuser> <database> <tables> <level>"; r_pg_user "${cmd[1]}" "${cmd[2]}" "${cmd[3]}" "${cmd[4]}" ;;
	pg-group) [[ ${#cmd[@]} == 6 || ${#cmd[@]} == 7 ]] || die "pg-group <group> <database> <approle> <rules> <level> [existing-member]"; r_pg_group "${cmd[1]}" "${cmd[2]}" "${cmd[3]}" "${cmd[4]}" "${cmd[5]}" "${cmd[6]:-}" ;;
	pg-closed) [[ ${#cmd[@]} == 4 ]] || die "pg-closed <database> <rules> <hex-name>"; r_pg_closed "${cmd[1]}" "${cmd[2]}" "${cmd[3]}" ;;
	pg-member) [[ ${#cmd[@]} == 5 ]] || die "pg-member <dbuser> <database> <group> <level>"; r_pg_member "${cmd[1]}" "${cmd[2]}" "${cmd[3]}" "${cmd[4]}" ;;
	probe-pg) [[ ${#cmd[@]} == 5 || ${#cmd[@]} == 6 ]] || die "probe-pg <dbuser> <database> <tables> <level> [group]"; r_probe_pg "${cmd[1]}" "${cmd[2]}" "${cmd[3]}" "${cmd[4]}" "${cmd[5]:-}" ;;
	revoke-pg) [[ ${#cmd[@]} == 3 || ${#cmd[@]} == 4 ]] || die "revoke-pg <dbuser> <database> [group]"; r_revoke_pg "${cmd[1]}" "${cmd[2]}" "${cmd[3]:-}" ;;
	revoke-mysql) [[ ${#cmd[@]} == 2 ]] || die "revoke-mysql <dbuser>"; r_revoke_mysql "${cmd[1]}" ;;
	probe-mysql) [[ ${#cmd[@]} == 5 ]] || die "probe-mysql <dbuser> <database> <table> <level>"; r_probe_mysql "${cmd[1]}" "${cmd[2]}" "${cmd[3]}" "${cmd[4]}" ;;
	probe-files) [[ ${#cmd[@]} == 3 ]] || die "probe-files <user> <mode:path>"; r_probe_files "${cmd[1]}" "${cmd[2]}" ;;
	jump-allow) [[ ${#cmd[@]} == 4 ]] || die "jump-allow <label> <key> <host:port>"; r_jump_allow "${cmd[1]}" "${cmd[2]}" "${cmd[3]}" ;;
	jump-deny) [[ ${#cmd[@]} == 2 ]] || die "jump-deny <label>"; r_jump_deny "${cmd[1]}" ;;
	*) die "unknown recipe: ${cmd[0]}" ;;
esac
