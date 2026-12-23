# Security policy

## Report a problem

Use **Report a vulnerability** on the repository's Security tab. Please don't open a public
issue, and leave out live tokens, cookies and browser profiles.

Only the latest release and `main` receive fixes.

## What is protected

- Each `hands` server belongs to one session and one folder. Writing and commands are refused
  until you allow them, and permission expires.
- The web address needs your token or a completed sign-in.
- Files that control Handcium's own access are blocked, including through renamed folders,
  links and alternate paths.

Ways around any of these are in scope. So are commands that keep running after web access is
turned off.

## What is not protected

A chat that you give the whole computer can read everything you can. A web page or message
could trick it into sending that data elsewhere. Give it one folder unless you need more, and
turn access off when you finish.
