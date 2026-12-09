# 0003: The sign-in link opens a button, it does not sign in

Status: accepted, milestone 1.

## Context

Email links that sign in on `GET` break in practice: corporate mail scanners and chat link previews fetch every link in
a message, and the one-time token is gone before the person clicks. They are also open to login CSRF: an attacker mails
themselves a link and gets a victim's browser to open it, signing the victim into the attacker's account.

## Decision

`GET /auth/email/confirm?token=` only renders a page with a button, and sets a random value in a `SameSite=Strict`
cookie. The button posts the token together with that value. The server consumes the token only when the posted value
matches the cookie.

The request that asks for a link always answers `202`, and the work (look up, create the token, send the mail) happens
in the background, so neither the answer nor its timing reveals whether an address belongs to a member.

## Consequences

One more click, in exchange for a link that survives scanners. The page sets `Referrer-Policy: no-referrer` and
`Cache-Control: no-store`, and the request log never records query strings.

Sending in the background means a send that fails is only logged. When notifications move to the job table in
milestone 5, sends get retries.
