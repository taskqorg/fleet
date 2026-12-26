#!/bin/bash
# fleet-provision: the only command Fleet's provisioner key may run as root on a project server
# (docs/designs/fleet-project-access.md#recipes). Installed by the owner once per server (access_server_add answers the
# command); each run reads one recipe from SSH_ORIGINAL_COMMAND, checks every argument against a strict pattern and
# refuses anything else. Secrets (a database password) come on standard input, never as arguments.
set -euo pipefail
shopt -s dotglob # a folder whose name starts with a dot is taken away like any other
umask 022
FLEET_PROVISION_VERSION=9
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
# PostgreSQL tables: names, or * followed by rules: -name (no access), =name (read only), %name:col:...:!col (by column:
# SELECT on every column but the !col ones, UPDATE on the plain ones for write, no INSERT or DELETE).
P_PGNAME='^[a-z_][a-z0-9_]{0,62}$'
# (checked item by item in pg_tables_valid: one regular expression with nested counts is too large for some engines)
PG_TIMEOUT=120s

# pg_tables_valid <tables>: names (at most 200), or * followed by at most 199 rules: -name, =name, %name:col:...:!col.
pg_tables_valid() {
	local s=$1 items t parts c
	[[ -n "$s" && ${#s} -le 16000 && "$s" != *, && "$s" != ,* && "$s" != *,,* ]] || return 1
	IFS=',' read -ra items <<< "$s"
	(( ${#items[@]} >= 1 && ${#items[@]} <= 200 )) || return 1
	if [[ "${items[0]}" == '*' ]]; then
		for t in "${items[@]:1}"; do
			case "$t" in
				[-=]*) [[ "${t:1}" =~ $P_PGNAME ]] || return 1 ;;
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
	(cd / && env -i PATH="$PATH" runuser -u postgres -- psql -X -q -v ON_ERROR_STOP=1 -U postgres "$@")
}

# pg_tables_split <tables>: sets PG_ALL (1 for *), PG_LIST (the named tables), PG_EXCLUDE (no access), PG_RO (read
# only) and PG_COLS (by-column rules, each table:col:...:!col).
pg_tables_split() {
	PG_ALL=0; PG_LIST=(); PG_EXCLUDE=(); PG_RO=(); PG_COLS=()
	local items t; IFS=',' read -ra items <<< "$1"
	for t in "${items[@]}"; do
		case "$t" in
			'*') PG_ALL=1 ;;
			-*) PG_EXCLUDE+=("${t#-}") ;;
			=*) PG_RO+=("${t#=}") ;;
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

mysql_root() ( # Debian's maintenance file when present, else root by socket with local password and socket options
	unset MYSQL_PWD MYSQL_UNIX_PORT
	export MYSQL_TEST_LOGIN_FILE=/dev/null
	if [[ -r /etc/mysql/debian.cnf ]]; then
		mysql --defaults-file=/etc/mysql/debian.cnf "$@"
	else
		mysql --user=root --host=localhost --protocol=SOCKET "$@"
	fi
)

read_password() {
	local pw
	IFS= read -r pw || true
	[[ "$pw" =~ $P_PW ]] || die "bad password on standard input (not shown)"
	printf '%s' "$pw"
}

# reload_sshd: sshd takes the files on disk; a failure leaves the reason in SSHD_WHY. When the configuration is sound
# and systemd cannot reload it, the listener gets one HUP and must write its pid file again.
reload_sshd() {
	sshd -t || { SSHD_WHY="sshd -t refuses the configuration; run sshd -t on the server and fix what it names"; return 1; }
	local err file pid
	err=$(systemctl reload ssh 2>&1 || systemctl reload sshd 2>&1 || service ssh reload 2>&1) && return
	SSHD_WHY="systemd cannot reload ssh (${err//$'\n'/; }) and no running sshd listener was found; check 'systemctl status ssh' and reboot the server if systemd does not answer"
	file=$(sshd -T 2>/dev/null | awk 'tolower($1)=="pidfile"{print $2}') || true
	pid=$(cat "$file" 2>/dev/null) || true
	[[ "$pid" =~ ^[1-9][0-9]*$ && "$(ps -o comm= -p "$pid")" == sshd ]] && kill -HUP "$pid" || return 1
	sleep 2
	if [[ "$(ps -o comm= -p "$pid")" == sshd && "$(cat "$file" 2>/dev/null)" == "$pid" ]]; then
		echo "warning: systemd cannot reload ssh, sshd reloaded by HUP; check that systemd answers on this server" >&2
		return 0
	fi
	SSHD_WHY="systemd cannot reload ssh and sshd did not come back after HUP; keep open sessions, then start ssh from the server console or reboot"
	return 1
}

# sshd_apply <file> <what>: installs the sshd file from standard input. When sshd does not take it, the file that was
# there before is put back (none for a new one).
sshd_apply() {
	local f=$1 old="$1.fleet-backup" # not *.conf: sshd does not read it
	rm -f "$old"
	[[ ! -f "$f" ]] || cp -p "$f" "$old"
	cat > "$f"
	if ! reload_sshd; then
		if [[ -f "$old" ]]; then mv -f "$old" "$f"; else rm -f "$f"; fi
		die "$2: $SSHD_WHY"
	fi
	rm -f "$old"
}

# --- recipes -------------------------------------------------------------------------------------------------------

r_version() { echo "fleet-provision $FLEET_PROVISION_VERSION"; }

# os-user <user> <key> <paths>: an SFTP-only user chrooted to /srv/fleet/<user>, each path bind-mounted read-only (ro)
# or read-write (rw) under it by its base name, TCP forwarding only to the local database ports.
r_os_user() {
	local user=$1 key=$2 paths=$3
	want "$user" "$P_USER" user; want "$key" "$P_KEY" key; want "$paths" "$P_PATHS" paths
	local root="$ROOTS/$user" rw=0 items=() item other
	# The whole list is checked before anything changes; a folder is mounted by its last name, so that must be its own.
	[[ "$paths" == "-" ]] || IFS=',' read -ra items <<< "$paths"
	for item in "${items[@]+"${items[@]}"}"; do
		local src=${item#*:}
		[[ "$src" != *..* && ! "$src" =~ (^|/)\.(/|$) && "$src" != / && "$src" != */ ]] || die "bad path: $src"
		[[ -d "$src" ]] || die "no folder: $src"
		for other in "${items[@]#*:}"; do
			[[ "$other" == "$src" || "${other##*/}" != "${src##*/}" ]] || die "same folder name: $src and $other"
		done
	done
	id -u "$user" >/dev/null 2>&1 || useradd --system --no-create-home --home-dir / --shell /usr/sbin/nologin "$user"
	mkdir -p "$root" "$KEYS"
	chown root:root "$ROOTS" "$root"; chmod 0755 "$ROOTS" "$root"
	echo "ssh-ed25519 $key $user" > "$KEYS/$user"; chmod 0644 "$KEYS/$user"
	# Mounts: drop the user's mounts that are no longer wanted, add the wanted ones.
	local wanted=()
	if [[ "$paths" != "-" ]]; then
		for item in "${items[@]}"; do
			local mode=${item%%:*} src=${item#*:}
			local dst; dst="$root/$(basename "$src")"
			wanted+=("$dst")
			[[ "$mode" == rw ]] && rw=1
			mkdir -p "$dst"
			# A bind mount is the same file as its source; another one is left from a folder that moved.
			if mountpoint -q "$dst" && [[ ! "$dst" -ef "$src" ]]; then umount "$dst"; fi
			if ! mountpoint -q "$dst"; then mount --bind "$src" "$dst"; fi
			if [[ "$mode" == ro ]]; then mount -o remount,bind,ro "$dst"; else mount -o remount,bind,rw "$dst"; fi
			sed -i "\\#^[^ ]* ${dst//./[.]} none bind#d" /etc/fstab
			echo "$src $dst none bind,$mode,x-fleet 0 0" >> /etc/fstab
			# Read, and write for rw, for the user: the files' own modes, else an ACL when setfacl exists.
			local need=(-r "$src" -a -x "$src")
			[[ "$mode" != rw ]] || need+=(-a -w "$src")
			if ! runuser -u "$user" -- test "${need[@]}"; then
				command -v setfacl >/dev/null || die "$user cannot use $src ($mode) and setfacl is missing (apt install acl)"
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
			sed -i "\\#^[^ ]* ${dst//./[.]} none bind#d" /etc/fstab
			rmdir "$dst" 2>/dev/null || echo "warning: $dst is not empty; left in place, not mounted" >&2
		fi
	done
	local force="internal-sftp -R"
	[[ $rw == 1 ]] && force="internal-sftp"
	sshd_apply "/etc/ssh/sshd_config.d/fleet-$user.conf" "sshd configuration for $user not applied" <<EOF
# fleet-provision $FLEET_PROVISION_VERSION: Fleet agent access for $user
Match User $user
	AuthorizedKeysFile $KEYS/%u
	ChrootDirectory $root
	ForceCommand $force
	AllowTcpForwarding local
	AllowStreamLocalForwarding no
	PermitOpen 127.0.0.1:3306 127.0.0.1:5432
	PermitTTY no
	X11Forwarding no
	AllowAgentForwarding no
	PasswordAuthentication no
EOF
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
			sed -i "\\#^[^ ]* ${dst//./[.]} none bind#d" /etc/fstab
			rmdir "$dst"
		done
		rmdir "$root"
	fi
	rm -f "/etc/ssh/sshd_config.d/fleet-$user.conf" "$KEYS/$user"
	reload_sshd || die "access files of $user removed, but sshd not reloaded: $SSHD_WHY"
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
		for t in "${PG_RO[@]+"${PG_RO[@]}"}"; do
			grants+=$'\n'"REVOKE ALL ON TABLE public.\"$t\" FROM $u;"
			grants+=$'\n'"SELECT format('GRANT SELECT ON TABLE public.%I TO $u', relname) FROM pg_class WHERE oid = 'public.\"$t\"'::regclass AND relkind IN ('r', 'p') \\gexec"
		done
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

# probe-pg <dbuser> <database> <tables> <level>: as the user over 127.0.0.1: reading the first granted table works; for
# read, there is no INSERT privilege on that table; each excluded table is refused.
r_probe_pg() (
	local u=$1 database=$2 tables=$3 level=$4
	want "$u" "$P_DBUSER" "database user"; want "$database" "$P_PGNAME" database; { pg_tables_valid "$tables" || die "bad tables: $tables"; }; want "$level" "$P_LEVEL" level
	local pw; pw=$(read_password)
	local passfile; passfile=$(mktemp); chmod 0600 "$passfile"
	trap 'rm -f "$passfile"' EXIT
	printf '127.0.0.1:5432:%s:%s:%s\n' "$database" "$u" "$pw" > "$passfile"
	as_user() {
		# Inherited libpq settings can override the password or redirect the connection.
		(cd / && env -i PATH="$PATH" PGPASSFILE="$passfile" psql -X -q -A -t -v ON_ERROR_STOP=1 -h 127.0.0.1 -p 5432 -U "$u" -d "$database" -w "$@")
	}
	pg_tables_split "$tables"
	local table t wt="" wrote=0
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
		# A write affecting no rows works even on a table with generated columns.
		wt=$table
		if [[ $PG_ALL == 1 ]]; then
			wt=$(echo "SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p') AND has_table_privilege(c.oid, 'INSERT') ORDER BY 1 LIMIT 1" | as_user) || die "probe: $u cannot list its tables"
		fi
		if [[ -n "$wt" ]]; then
			want "$wt" "$P_PGNAME" table
			printf 'BEGIN READ WRITE;\nDELETE FROM public."%s" WHERE false;\nROLLBACK;\n' "$wt" | as_user >/dev/null || die "probe: $u cannot write $database.$wt"
			wrote=1
			echo "write ok $database.$wt"
		fi
		for t in "${PG_RO[@]+"${PG_RO[@]}"}"; do
			echo "SELECT 1 FROM public.\"$t\" LIMIT 1" | as_user >/dev/null || die "probe: $u cannot read read-only $database.$t"
			if printf 'BEGIN READ WRITE;\nDELETE FROM public."%s" WHERE false;\nROLLBACK;\n' "$t" | as_user >/dev/null 2>&1; then
				die "probe: $u may write read-only $database.$t"
			fi
			echo "read only $database.$t"
		done
	fi
	local c x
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
		if printf 'BEGIN READ WRITE;\nDELETE FROM public."%s" WHERE false;\nROLLBACK;\n' "$PGC_TABLE" | as_user >/dev/null 2>&1; then
			die "probe: $u may delete from $database.$PGC_TABLE"
		fi
		echo "by column $database.$PGC_TABLE"
	done
	if [[ "$level" == write && $wrote == 0 ]]; then die "probe: $u may write no table in $database"; fi
	if [[ "$level" == read ]]; then
		local result
		result=$(printf "SELECT has_any_column_privilege('public.\"%s\"', 'INSERT');\n" "$table" | as_user) \
			|| die "probe: cannot check insert privilege on $database.$table"
		[[ "$result" != t ]] || die "probe: $u may write $database.$table"
		[[ "$result" == f ]] || die "probe: cannot check insert privilege on $database.$table"
		echo "write refused $database.$table"
	fi
	for t in "${PG_EXCLUDE[@]+"${PG_EXCLUDE[@]}"}"; do
		if echo "SELECT 1 FROM public.\"$t\" LIMIT 1" | as_user >/dev/null 2>&1; then die "probe: $u may read excluded $database.$t"; fi
		echo "excluded refused $database.$t"
	done
	echo "ok probe-pg $u"
)

# revoke-pg <dbuser> <database>: ends the user's sessions, drops its privileges and role, removes its pg_hba.conf lines.
r_revoke_pg() {
	local u=$1 database=$2
	want "$u" "$P_DBUSER" "database user"; want "$database" "$P_PGNAME" database
	if [[ -n "$(echo "SELECT 1 FROM pg_roles WHERE rolname = '$u'" | pg_root -A -t)" ]]; then
		pg_root -A -t >/dev/null <<SQL
SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = '$u';
\connect "$database"
DROP OWNED BY $u;
DROP ROLE $u;
SQL
	fi
	pg_hba_set "$u" -
	echo "ok revoke-pg $u"
}

r_revoke_mysql() {
	local u=$1
	want "$u" "$P_DBUSER" "database user"
	mysql_root -e "DROP USER IF EXISTS '$u'@'127.0.0.1'; DROP USER IF EXISTS '$u'@'localhost';"
	echo "ok revoke-mysql $u"
}

# probe-mysql <dbuser> <database> <table|*> <level>: reading works; for read, planning an insert is refused.
r_probe_mysql() (
	local u=$1 database=$2 table=$3 level=$4
	want "$u" "$P_DBUSER" "database user"; want "$database" "$P_NAME" database; want "$table" "$P_TABLES" table; want "$level" "$P_LEVEL" level
	local pw; pw=$(read_password)
	local cnf; cnf=$(mktemp); chmod 0600 "$cnf"
	trap 'rm -f "$cnf"' EXIT
	printf '[client]\nuser=%s\npassword=%s\nhost=127.0.0.1\nport=3306\n' "$u" "$pw" > "$cnf"
	as_user() {
		# MySQL still reads .mylogin.cnf with --defaults-file unless redirected.
		MYSQL_TEST_LOGIN_FILE=/dev/null mysql --defaults-file="$cnf" "$@"
	}
	if [[ "$table" == "*" ]]; then
		table=$(as_user -N -B -e "SHOW TABLES FROM $(sql_ident "$database")" | head -1)
		[[ -n "$table" ]] || die "probe: $u sees no table in $database"
	fi
	want "$table" "$P_NAME" table
	as_user -N -B -e "SELECT 1 FROM $(sql_ident "$database").$(sql_ident "$table") LIMIT 1" >/dev/null \
		|| die "probe: $u cannot read $database.$table"
	echo "read ok $database.$table"
	if [[ "$level" == read ]]; then
		local result
		if result=$(as_user -e "EXPLAIN INSERT INTO $(sql_ident "$database").$(sql_ident "$table") () VALUES ()" 2>&1); then
			die "probe: $u may write $database.$table"
		fi
		[[ "$result" == *"ERROR 1142 (42000)"* || "$result" == *"ERROR 1143 (42000)"* ]] \
			|| die "probe: cannot check insert privilege on $database.$table: $result"
		echo "write refused $database.$table"
	fi
	echo "ok probe-mysql $u"
)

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

# jump-allow <label> <key> <host:port>: on a jump server, the key may also forward to host:port as fleet-jump, and only
# to the targets allowed it. One line per key: sshd reads only the first line that matches.
r_jump_allow() {
	local label=$1 key=$2 target=$3
	want "$label" "$P_LABEL" label; want "$key" "$P_KEY" key; want "$target" "$P_TARGET" target
	id -u fleet-jump >/dev/null 2>&1 || useradd --system --no-create-home --home-dir / --shell /usr/sbin/nologin fleet-jump
	mkdir -p "$KEYS"; touch "$KEYS/fleet-jump"
	local f="$KEYS/fleet-jump" open lock
	exec {lock}<"$KEYS"; flock -x "$lock" # two allows at once would each drop the other's target
	open=$({ grep -F " ssh-ed25519 $key " "$f" | grep -o 'permitopen="[^"]*"' || true; echo "permitopen=\"$target\""; } | awk '!seen[$0]++' | paste -sd, -)
	{ grep -vF " ssh-ed25519 $key " "$f" | grep -v " fleet:$label\$" || true; echo "restrict,port-forwarding,$open ssh-ed25519 $key fleet:$label"; } > "$f.new"
	chmod 0644 "$f.new"; mv "$f.new" "$f"
	# Written when missing, and again when an earlier version's block lacks a line.
	if ! grep -qs AllowStreamLocalForwarding /etc/ssh/sshd_config.d/fleet-jump.conf; then
		sshd_apply /etc/ssh/sshd_config.d/fleet-jump.conf "fleet-jump configuration not applied" <<EOF
# fleet-provision $FLEET_PROVISION_VERSION: forwarding only, for the servers behind this one
Match User fleet-jump
	AuthorizedKeysFile $KEYS/%u
	AllowTcpForwarding local
	AllowStreamLocalForwarding no
	ForceCommand /usr/sbin/nologin
	PermitTTY no
	X11Forwarding no
	AllowAgentForwarding no
	PasswordAuthentication no
EOF
	fi
	echo "ok jump-allow $label"
}

r_jump_deny() {
	local label=$1
	want "$label" "$P_LABEL" label
	if [[ -f "$KEYS/fleet-jump" ]]; then
		local lock
		exec {lock}<"$KEYS"; flock -x "$lock"
		sed -i "/ fleet:$label\$/d" "$KEYS/fleet-jump"
	fi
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
	tp 1 '*,-sessions,=email_sends,%app_users:banned_until:!password_hash'; tp 0 'task,=host'
	tp 0 ''; tp 0 'a,'; tp 0 '*,%t:'; tp 0 '*,%t::a'; tp 0 '*,%app_users'; tp 0 "*,%app_users:a'b"; tp 0 '*,%app_users:!!a'; tp 0 '*,=A'
	t 1 fleet "$P_PGNAME"; t 0 'fleet"' "$P_PGNAME"; t 0 'Fleet' "$P_PGNAME"
	pg_tables_split '*,-host,-run_token'
	if [[ "$PG_ALL ${#PG_LIST[@]} ${PG_EXCLUDE[*]}" == "1 0 host run_token" ]]; then ok=$((ok+1)); else bad=$((bad+1)); echo "FAIL pg_tables_split"; fi
	pg_tables_split '*,-sessions,=email_sends,%app_users:banned_until:deleted_at:!password_hash'
	pg_col_split "${PG_COLS[0]}"
	if [[ "${PG_EXCLUDE[*]}|${PG_RO[*]}|$PGC_TABLE|${PGC_UPDATE[*]}|${PGC_HIDE[*]}|$(pg_quote_list "${PGC_HIDE[@]}")" == "sessions|email_sends|app_users|banned_until deleted_at|password_hash|'password_hash'" ]]; then ok=$((ok+1)); else bad=$((bad+1)); echo "FAIL pg rules split"; fi
	echo "self-test: $ok ok, $bad failed"
	[[ $bad == 0 ]]
}

# --- dispatch ------------------------------------------------------------------------------------------------------

if [[ "${1:-}" == install ]]; then install_self "${2:-}"; exit; fi
if [[ "${1:-}" == --self-test ]]; then self_test; exit; fi
if [[ "${1:-}" == --check-tables ]]; then pg_tables_valid "${2:-}"; exit; fi
[[ -n "${SSH_ORIGINAL_COMMAND:-}" ]] || die "run through Fleet's provisioner key (or: install <key>, --self-test, --check-tables <tables>)"
read -ra cmd <<< "$SSH_ORIGINAL_COMMAND"
[[ ${#cmd[@]} -le 6 ]] || die "too many arguments"
case "${cmd[0]}" in
	version) r_version ;;
	self-update) [[ ${#cmd[@]} == 2 ]] || die "self-update <sha256>"; r_self_update "${cmd[1]}" ;;
	os-user) [[ ${#cmd[@]} == 4 ]] || die "os-user <user> <key> <paths>"; r_os_user "${cmd[1]}" "${cmd[2]}" "${cmd[3]}" ;;
	revoke-os-user) [[ ${#cmd[@]} == 2 ]] || die "revoke-os-user <user>"; r_revoke_os_user "${cmd[1]}" ;;
	mysql-user) [[ ${#cmd[@]} == 5 ]] || die "mysql-user <dbuser> <database> <tables> <level>"; r_mysql_user "${cmd[1]}" "${cmd[2]}" "${cmd[3]}" "${cmd[4]}" ;;
	mysql-databases) [[ ${#cmd[@]} == 1 ]] || die "mysql-databases"; r_mysql_databases ;;
	pg-databases) [[ ${#cmd[@]} == 1 ]] || die "pg-databases"; r_pg_databases ;;
	pg-user) [[ ${#cmd[@]} == 5 ]] || die "pg-user <dbuser> <database> <tables> <level>"; r_pg_user "${cmd[1]}" "${cmd[2]}" "${cmd[3]}" "${cmd[4]}" ;;
	probe-pg) [[ ${#cmd[@]} == 5 ]] || die "probe-pg <dbuser> <database> <tables> <level>"; r_probe_pg "${cmd[1]}" "${cmd[2]}" "${cmd[3]}" "${cmd[4]}" ;;
	revoke-pg) [[ ${#cmd[@]} == 3 ]] || die "revoke-pg <dbuser> <database>"; r_revoke_pg "${cmd[1]}" "${cmd[2]}" ;;
	revoke-mysql) [[ ${#cmd[@]} == 2 ]] || die "revoke-mysql <dbuser>"; r_revoke_mysql "${cmd[1]}" ;;
	probe-mysql) [[ ${#cmd[@]} == 5 ]] || die "probe-mysql <dbuser> <database> <table> <level>"; r_probe_mysql "${cmd[1]}" "${cmd[2]}" "${cmd[3]}" "${cmd[4]}" ;;
	probe-files) [[ ${#cmd[@]} == 3 ]] || die "probe-files <user> <mode:path>"; r_probe_files "${cmd[1]}" "${cmd[2]}" ;;
	jump-allow) [[ ${#cmd[@]} == 4 ]] || die "jump-allow <label> <key> <host:port>"; r_jump_allow "${cmd[1]}" "${cmd[2]}" "${cmd[3]}" ;;
	jump-deny) [[ ${#cmd[@]} == 2 ]] || die "jump-deny <label>"; r_jump_deny "${cmd[1]}" ;;
	*) die "unknown recipe: ${cmd[0]}" ;;
esac
