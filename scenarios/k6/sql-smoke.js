// sql-smoke.js: smoke test for the k6 build with xk6-sql and its Postgres
// driver. It answers two questions about the extension:
//
//   a. Does sql.open work outside the init context? The script opens the
//      connection on the first iteration of the VU, not at the top level.
//   b. Does db.exec without arguments send a string with several statements
//      as one simple query? And does a failing statement in that string leave
//      the session in an aborted transaction until ROLLBACK?
//
// The script reads the connection from the environment variables host, port,
// user, password, db and sslmode. Every check must pass; the threshold on the
// built-in "checks" metric fails the k6 run (exit code 99) otherwise.
import { check } from "k6";
import sql from "k6/x/sql";
import driver from "k6/x/sql/driver/postgres";

export const options = {
  vus: 1,
  iterations: 2,
  thresholds: {
    checks: ["rate==1"],
  },
};

const url =
  "postgres://" +
  encodeURIComponent(__ENV.user) +
  ":" +
  encodeURIComponent(__ENV.password) +
  "@" +
  __ENV.host +
  ":" +
  __ENV.port +
  "/" +
  encodeURIComponent(__ENV.db) +
  "?sslmode=" +
  (__ENV.sslmode || "disable");

// Returns msg without the password. A driver error can contain the whole URL,
// and the script logs such errors.
function redact(msg) {
  const pw = __ENV.password;
  if (!pw) {
    return msg;
  }
  return msg.split(encodeURIComponent(pw)).join("***").split(pw).join("***");
}

// One connection handle per VU. It stays undefined during init.
let db;

// Returns the error message of fn, or "" if fn did not throw.
function errorOf(fn) {
  try {
    fn();
    return "";
  } catch (e) {
    return String(e);
  }
}

function count() {
  return db.query("SELECT count(*)::int AS n FROM k6_smoke")[0].n;
}

// An exception that the script does not expect, such as a wrong password,
// must fail the run. k6 alone only logs it and goes on with exit code 0, so
// the default function turns it into a failed check.
export default function () {
  try {
    smoke();
  } catch (e) {
    console.error("unexpected error: " + redact(String(e)));
    check(String(e), { "no unexpected error": () => false });
  }
}

function smoke() {
  // Question a: open lazily, on the first iteration of this VU.
  if (db === undefined) {
    const openError = errorOf(() => {
      // One connection, so that every call below runs in the same session.
      // The checks for the aborted transaction depend on this.
      db = sql.open(driver, url, { max_open_conns: 1 });
    });
    check(openError, {
      "a: sql.open works outside the init context": (e) => e === "",
    });
    if (openError !== "") {
      console.error("sql.open failed: " + redact(openError));
      return;
    }
  }

  // Question b, part 1: several statements in one exec call. The statements
  // after the first one run only if the whole string is one simple query.
  db.exec("DROP TABLE IF EXISTS k6_smoke; CREATE TABLE k6_smoke (v int);");
  check(
    errorOf(() =>
      db.exec(
        "BEGIN;" +
          " SELECT set_config('x.y', '1', true);" +
          " INSERT INTO k6_smoke SELECT current_setting('x.y')::int;" +
          " SELECT 1;" +
          " COMMIT;",
      ),
    ),
    {
      "b: exec with several statements succeeds": (e) => e === "",
    },
  );
  check(count(), {
    "b: all statements ran, including the one that reads the transaction setting": (n) => n === 1,
  });

  // Question b, part 2: a failing statement in the middle of the string.
  const failure = errorOf(() =>
    db.exec(
      "BEGIN;" +
        " INSERT INTO k6_smoke VALUES (10);" +
        " SELECT 1/0;" +
        " INSERT INTO k6_smoke VALUES (11);" +
        " COMMIT;",
    ),
  );
  check(failure, {
    "b: failing statement makes exec throw": (e) => e.includes("division by zero"),
  });

  // The COMMIT in the string did not run, so the session is still in the
  // aborted transaction and rejects every command until ROLLBACK.
  const aborted = errorOf(() => db.query("SELECT 1"));
  check(aborted, {
    "b: session stays in an aborted transaction after the failure": (e) =>
      e.includes("current transaction is aborted"),
  });

  check(errorOf(() => db.exec("ROLLBACK")), {
    "b: ROLLBACK ends the aborted transaction": (e) => e === "",
  });
  check(errorOf(() => db.query("SELECT 1")), {
    "b: session works again after ROLLBACK": (e) => e === "",
  });
  check(count(), {
    "b: statements before and after the failure left no rows": (n) => n === 1,
  });

  db.exec("DROP TABLE IF EXISTS k6_smoke");
}
