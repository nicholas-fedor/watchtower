---
title: Email Notifications
weight: 3
---
To send email, set the [`notification-url`](../../../configuration/notifications/#notification-url) configuration option to the URL of Shoutrrr's [SMTP service](https://shoutrrr.nickfedor.com/latest/services/email/smtp/).

{{< callout type="warning" >}}
Watchtower v2 removes the [legacy email options](../deprecation-notice/#email-notifications). The [migration tool](../migration-tool/) converts them.

{{< /callout >}}

```yaml {filename="docker-compose.yml"}
services:
  watchtower:
    image: nickfedor/watchtower:latest
    environment:
      WATCHTOWER_NOTIFICATION_URL: 'smtp://USERNAME:PASSWORD@smtp.example.com:587/?fromaddress=sender@example.com&toaddresses=recipient@example.com'
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
```

Replace the following:

- *`USERNAME`*: the user name for your SMTP server, with an `@` in it written as `%40`
- *`PASSWORD`*: the password for your SMTP server, percent-encoded

Use your SMTP server's host name in place of `smtp.example.com` and your own addresses in place of `sender@example.com` and `recipient@example.com`.

- With STARTTLS, the server's certificate must be valid for the host name in the URL.
- If sending times out, add `&timeout=30s`. The default is 10 seconds.
- To test a URL, use the [Shoutrrr CLI](https://shoutrrr.nickfedor.com/installation/).

## Common SMTP configurations

{{< tabs >}}

{{< tab name="Gmail" >}}

```text
smtp://GMAIL_USER%40gmail.com:APP_PASSWORD@smtp.gmail.com:587/?fromaddress=GMAIL_USER%40gmail.com&toaddresses=TO_ADDRESS&encryption=ExplicitTLS&usestarttls=yes&timeout=30s
```

Replace the following:

- *`GMAIL_USER`*: the part of your Gmail address before the `@`
- *`APP_PASSWORD`*: your Gmail password, or an App Password
- *`TO_ADDRESS`*: the address that receives the notifications, with its `@` written as `%40`

If your account uses two-factor authentication, use an [App Password](https://support.google.com/accounts/answer/185833) without its spaces. Don't add `&auth=OAuth2`, which expects an access token instead of a password.

{{< /tab >}}

{{< tab name="AWS SES" >}}

```text
smtp://SMTP_USERNAME:SMTP_PASSWORD@email-smtp.REGION.amazonaws.com:587/?fromaddress=FROM_ADDRESS&toaddresses=TO_ADDRESS&encryption=ExplicitTLS&usestarttls=yes&timeout=30s
```

Replace the following:

- *`SMTP_USERNAME`*: the user name of your Amazon SES SMTP credentials
- *`SMTP_PASSWORD`*: the password of your Amazon SES SMTP credentials, percent-encoded
- *`REGION`*: the AWS Region of your Amazon SES endpoint, such as `us-east-1`
- *`FROM_ADDRESS`*: a verified sender address, with its `@` written as `%40`
- *`TO_ADDRESS`*: the address that receives the notifications, with its `@` written as `%40`

{{< /tab >}}

{{< tab name="Microsoft 365" >}}

```text
smtp://MAILBOX@smtp.office365.com:587/?fromaddress=FROM_ADDRESS&toaddresses=TO_ADDRESS&clientid=CLIENT_ID&clientsecret=CLIENT_SECRET&scopes=https%3A%2F%2Foutlook.office365.com%2F.default&tokenurl=https%3A%2F%2Flogin.microsoftonline.com%2FTENANT_ID%2Foauth2%2Fv2.0%2Ftoken&requirestarttls=yes&timeout=30s
```

Replace the following:

- *`MAILBOX`*: the address of the sending mailbox, with its `@` written as `%40`
- *`FROM_ADDRESS`*: the sender address, with its `@` written as `%40`
- *`TO_ADDRESS`*: the address that receives the notifications, with its `@` written as `%40`
- *`CLIENT_ID`*: the application (client) ID of your app registration
- *`CLIENT_SECRET`*: the client secret of your app registration, percent-encoded
- *`TENANT_ID`*: your Microsoft Entra tenant ID

Follow Shoutrrr's [Microsoft 365 guide](https://shoutrrr.nickfedor.com/latest/guides/microsoft-365/) to register the app and give it access to the mailbox.

Toward the end of January 2027, Exchange Online [starts to turn off Basic authentication for SMTP AUTH](https://techcommunity.microsoft.com/blog/exchange/reminder-smtp-auth-basic-authentication-will-be-disabled-by-default-soon/4583078) in a gradual rollout. A URL with a password stops working once Microsoft makes the change in your tenant.

{{< /tab >}}

{{< tab name="Other Servers" >}}

For a server that uses TLS from the start, such as on port 465:

```text
smtp://USERNAME:PASSWORD@smtp.example.com:465/?fromaddress=FROM_ADDRESS&toaddresses=TO_ADDRESS&encryption=ImplicitTLS&usestarttls=no
```

For a server without encryption or a login, such as on port 25:

```text
smtp://smtp.example.com:25/?fromaddress=FROM_ADDRESS&toaddresses=TO_ADDRESS&encryption=None&usestarttls=no
```

Replace the following:

- *`USERNAME`*: the user name for your SMTP server, with an `@` in it written as `%40`
- *`PASSWORD`*: the password for your SMTP server, percent-encoded
- *`FROM_ADDRESS`*: the sender address, with its `@` written as `%40`
- *`TO_ADDRESS`*: the address that receives the notifications, with its `@` written as `%40`

Without encryption, Shoutrrr refuses to send a password to any server other than `localhost`.

{{< /tab >}}

{{< /tabs >}}
