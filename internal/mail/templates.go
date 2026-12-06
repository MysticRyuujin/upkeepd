package mail

import (
	"fmt"
	"html"
	"strings"
)

// The templates are plain Go rather than html/template files: there are five
// of them, they are short, and keeping them here means no embed directive and
// no chance of a template file going missing from the container.

// Invite is the message that brings someone into a household.
func Invite(householdName, inviterName, acceptURL string, expiresInDays int) Message {
	subject := fmt.Sprintf("%s invited you to %s on Upkeepd", inviterName, householdName)
	text := fmt.Sprintf(`%s invited you to join "%s" on Upkeepd.

Upkeepd tracks the recurring chores and maintenance a household shares.

Accept the invitation:
%s

This link works once and expires in %d days. If you were not expecting it,
ignore this message and nothing happens.`,
		inviterName, householdName, acceptURL, expiresInDays)

	return Message{
		Subject: subject,
		Text:    text,
		HTML: layout(subject, fmt.Sprintf(
			`<p><strong>%s</strong> invited you to join <strong>%s</strong> on Upkeepd.</p>
<p>Upkeepd tracks the recurring chores and maintenance a household shares.</p>
%s
<p class="muted">This link works once and expires in %d days. If you were not
expecting it, ignore this message and nothing happens.</p>`,
			html.EscapeString(inviterName), html.EscapeString(householdName),
			button(acceptURL, "Accept the invitation"), expiresInDays)),
	}
}

// PasswordReset carries a single-use link to set a new password.
func PasswordReset(displayName, resetURL string, expiresInHours int) Message {
	subject := "Reset your Upkeepd password"
	text := fmt.Sprintf(`Hello %s,

Someone asked to reset the password on your Upkeepd account.

Set a new password:
%s

This link works once and expires in %d hours.

If you did not ask for this, ignore the message. Your password does not
change until the link is used.`, displayName, resetURL, expiresInHours)

	return Message{
		Subject: subject,
		Text:    text,
		HTML: layout(subject, fmt.Sprintf(
			`<p>Hello %s,</p>
<p>Someone asked to reset the password on your Upkeepd account.</p>
%s
<p class="muted">This link works once and expires in %d hours. If you did not
ask for this, ignore the message: your password does not change until the
link is used.</p>`,
			html.EscapeString(displayName), button(resetURL, "Set a new password"), expiresInHours)),
	}
}

// VerifyEmail confirms an address belongs to the person who entered it.
func VerifyEmail(displayName, verifyURL string, expiresInHours int) Message {
	subject := "Confirm your email address"
	text := fmt.Sprintf(`Hello %s,

Confirm this address so Upkeepd can send you reminders and account mail:
%s

This link works once and expires in %d hours.`, displayName, verifyURL, expiresInHours)

	return Message{
		Subject: subject,
		Text:    text,
		HTML: layout(subject, fmt.Sprintf(
			`<p>Hello %s,</p>
<p>Confirm this address so Upkeepd can send you reminders and account mail.</p>
%s
<p class="muted">This link works once and expires in %d hours.</p>`,
			html.EscapeString(displayName), button(verifyURL, "Confirm this address"), expiresInHours)),
	}
}

// SecondFactorCode carries a sign-in code, for someone who cannot reach their
// authenticator app.
//
// A code rather than a link: a link in a message is followed by scanners and
// preview fetchers, and one that completed a sign-in would hand the session to
// whatever opened it first.
func SecondFactorCode(displayName, code string, expiresInMinutes int) Message {
	subject := "Your Upkeepd sign-in code"
	text := fmt.Sprintf(`Hello %s,

Your sign-in code is %s

It works once and expires in %d minutes.

If you did not try to sign in, someone has your password. Change it, and
check the devices signed in to your account.`, displayName, code, expiresInMinutes)

	return Message{
		Subject: subject,
		Text:    text,
		HTML: layout(subject, fmt.Sprintf(
			`<p>Hello %s,</p>
<p>Your sign-in code is:</p>
<p style="font-size:28px;font-weight:600;letter-spacing:4px;margin:24px 0">%s</p>
<p class="muted">It works once and expires in %d minutes. If you did not try to
sign in, someone has your password: change it, and check the devices signed in
to your account.</p>`,
			html.EscapeString(displayName), html.EscapeString(code), expiresInMinutes)),
	}
}

// Reminder is a due or overdue chore, sent to the address on the account.
func Reminder(title, body, taskURL string, overdue bool) Message {
	subject := title
	if overdue {
		subject = "Overdue: " + title
	}
	text := body
	if taskURL != "" {
		text += "\n\n" + taskURL
	}

	content := fmt.Sprintf("<p>%s</p>", html.EscapeString(body))
	if taskURL != "" {
		content += button(taskURL, "Open in Upkeepd")
	}
	return Message{Subject: subject, Text: text, HTML: layout(subject, content)}
}

// Test is what the admin settings screen sends to prove the relay works.
func Test(instanceURL string) Message {
	subject := "Upkeepd test message"
	text := fmt.Sprintf(`This is a test from your Upkeepd instance at %s.

If you are reading it, invites, password resets, and reminders by email will
all work.`, instanceURL)

	return Message{
		Subject: subject,
		Text:    text,
		HTML: layout(subject, fmt.Sprintf(
			`<p>This is a test from your Upkeepd instance at <strong>%s</strong>.</p>
<p>If you are reading it, invites, password resets, and reminders by email
will all work.</p>`, html.EscapeString(instanceURL))),
	}
}

// The palette is the app's light theme, so a message reads as the same
// product as the screen it links to.
const (
	colorPaper   = "#f8f9fa"
	colorSurface = "#ffffff"
	colorLine    = "#e0e2e5"
	colorInk     = "#16181a"
	colorMuted   = "#565b62"
	colorAccent  = "#1f5f4e"
	colorOnTint  = "#ffffff"

	fontStack = "-apple-system,BlinkMacSystemFont,'Segoe UI',Helvetica,Arial,sans-serif"
)

// Every style is inline. Gmail drops body styles, and some of its views drop
// the <style> block entirely, which left a white page and a dark button whose
// label took Gmail's own link blue. Templates still write class="muted" and
// plain <p>, and inlineStyles rewrites them, so the five messages stay
// readable as markup.
var inlineStyles = strings.NewReplacer(
	`<p class="muted">`, `<p style="margin:0 0 16px;color:`+colorMuted+`;font-size:14px;line-height:1.5">`,
	`<p>`, `<p style="margin:0 0 16px">`,
	`<p style="font-size:28px;`, `<p style="color:`+colorInk+`;font-size:28px;`,
)

// button renders a call to action that degrades to a readable link, because
// plenty of clients strip the styling and some strip the anchor entirely. The
// colour sits on the table cell as bgcolor as well as on the anchor: Outlook
// ignores padding and backgrounds on an <a>, and only the cell survives there.
func button(url, label string) string {
	safe := html.EscapeString(url)
	return fmt.Sprintf(
		`<table role="presentation" cellpadding="0" cellspacing="0" border="0" style="margin:8px 0 24px">
<tr><td bgcolor="%[3]s" style="border-radius:6px;background:%[3]s">
<a href="%[1]s" style="display:inline-block;padding:12px 22px;border-radius:6px;background:%[3]s;color:%[4]s;font-family:%[5]s;font-size:15px;font-weight:600;line-height:1.2;text-decoration:none"><span style="color:%[4]s">%[2]s</span></a>
</td></tr></table>
<p class="muted">Or paste this into your browser:<br><a href="%[1]s" style="color:%[3]s;word-break:break-all">%[1]s</a></p>`,
		safe, html.EscapeString(label), colorAccent, colorOnTint, fontStack)
}

// layout wraps content in the shared shell: a tinted page, a white card with
// the wordmark above it, and a footer. Tables rather than divs, because the
// page tint only survives in Gmail and Outlook as a bgcolor on a table.
func layout(title, content string) string {
	var b strings.Builder
	b.WriteString(`<!doctype html><html><head><meta charset="utf-8">`)
	b.WriteString(`<meta name="viewport" content="width=device-width,initial-scale=1">`)
	b.WriteString(`<meta name="color-scheme" content="light"><meta name="supported-color-schemes" content="light">`)
	fmt.Fprintf(&b, `<title>%s</title></head>`, html.EscapeString(title))
	fmt.Fprintf(&b, `<body style="margin:0;padding:0;background:%s">`, colorPaper)
	fmt.Fprintf(&b, `<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" border="0" bgcolor="%[1]s" style="background:%[1]s">
<tr><td align="center" style="padding:32px 16px">
<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" border="0" style="max-width:520px">
<tr><td style="padding:0 4px 14px;font-family:%[2]s;font-size:17px;font-weight:700;letter-spacing:-0.01em;color:%[3]s">Upkeepd</td></tr>
<tr><td bgcolor="%[4]s" style="background:%[4]s;border:1px solid %[5]s;border-top:4px solid %[3]s;border-radius:8px;padding:28px;font-family:%[2]s;font-size:16px;line-height:1.6;color:%[6]s">`,
		colorPaper, fontStack, colorAccent, colorSurface, colorLine, colorInk)
	fmt.Fprintf(&b, `<h1 style="margin:0 0 20px;font-size:19px;line-height:1.3;font-weight:600;color:%s">%s</h1>`,
		colorInk, html.EscapeString(title))
	b.WriteString(inlineStyles.Replace(content))
	fmt.Fprintf(&b, `</td></tr>
<tr><td align="center" style="padding:16px 4px 0;font-family:%s;font-size:12px;color:%s">Sent by Upkeepd</td></tr>
</table></td></tr></table></body></html>`, fontStack, colorMuted)
	return b.String()
}
