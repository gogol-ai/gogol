// shellQuote quotes one word for a POSIX shell: a word of safe characters
// as it is, anything else in single quotes, each ' written as '\''. The
// console builds every command it shows with it, so a command can be pasted
// as it is whatever a run, task or state directory is called.
"use strict";

function shellQuote(s) {
  s = String(s);
  if (s !== "" && /^[A-Za-z0-9_./:=@%+,-]+$/.test(s)) return s;
  return "'" + s.replace(/'/g, "'\\''") + "'";
}
