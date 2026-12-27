---
title: App Developer
---

# App Developer

New accounts receive the App Developer role (`app_developer`) when they sign in. Logos Admins manage roles in Logos. App Developers use the models of their team with their API keys.

The UI shows the role badge "App Developer" in the header menu. A user can
use the developer-only pages only if the user belongs to a team that has an
API key. Until then, the UI shows a **No Access** page.

## Account settings

Every authenticated user can manage personal passkeys, including users without a team or API key.
The procedure is the same for App Developers, App Admins, and Logos Admins.

1. Open the user menu at the bottom of the navigation.
2. Select **Account settings**.

On a mobile device, open the navigation first.
The user menu contains **Account settings** and **Log out**.

![User menu with Account settings](/img/roles/account-settings-menu.png)

The **Passkeys** list shows each passkey name and the date it was added.
The list belongs to your central account. It can include passkeys added through another application.
If you have no passkeys, the page shows **No passkeys yet**.

![Account settings — Passkeys](/img/roles/account-settings-passkeys.png)

### Add a passkey

1. Select **Add passkey**.
2. Enter a distinct **Passkey name**, such as `Personal laptop` or `Backup security key`.
3. Select **Add passkey** in the dialog.
4. Follow the browser or device instructions.

The browser can ask for a fingerprint, face check, device PIN, or security key.
The new passkey appears in the list after the account service saves it.
If you cancel the browser prompt, you can try again from the dialog.

![Account settings — Add passkey dialog](/img/roles/account-settings-add-passkey.png)

### Remove a passkey

**CAUTION:** Removal affects your central account and all applications that use this passkey.
Make sure another passkey or your usual TUM sign-in method is available.

1. Select **Remove** next to the passkey.
2. Check the passkey name and the account warning.
3. Select **Remove passkey** to confirm, or **Cancel** to keep it.

The removed passkey disappears from the list. Other passkeys remain available.
An account policy can disable removal. If an error occurs, the page keeps the passkey visible and shows an explanation.

![Account settings — Remove passkey confirmation](/img/roles/account-settings-remove-passkey.png)

If the list cannot load, select **Try again**.
If the error remains, contact your Logos administrator. See [Passkey Login](../passkey-login.md#account-api-access) for the required settings.

## Models

This page shows the model catalogue of the deployment. For each model, it
shows what the model supports (function calling, vision, reasoning) and where
Logos serves the model. You can search the list and open the details of a
model.

Use **Active models** to browse the catalogue. Use **Model requests** to request a model for your team.
Enter the Hugging Face repository name, select your team, and select **Vote for this model**.

![Models page](/img/roles/app-developer-models.png)

## My Workspace

This page is the own view of the developer. It shows the teams of the user and
the API keys in these teams. On this page, you can create, rotate and revoke
keys. You can also set model permissions for each key. Use this page to get the
secret that you need to call the [Logos API](../user/api-usage.md).

A key without custom permissions uses the model permissions of its team. A key
with **Override Team Permissions** uses its own providers and models. These can
include models that the team permissions do not include. The key settings show
all models of the selected providers. The **Models** page shows the models that
you can use now. For more information, see
[API Key Model Permissions](app-admin.md#api-key-model-permissions).

![My Workspace page](/img/roles/app-developer-my-workspace.png)

Monthly member budgets and key budgets apply to cloud usage.
If a budget reaches its limit, including $0, the key can still use permitted local models.
Local rate limits and model permissions still apply.
The budget message shows this distinction; it does not mean that the key is inactive.

![My Workspace — exhausted cloud budget with local models available](/img/roles/app-developer-my-workspace-budget.png)

### Choose a logging level

1. Open **My Workspace**.
2. Find your developer key in the team card.
3. Select **Expand models**.

If the key uses billing-only logging, then Logos asks for your choice the first time you open it.

![My Workspace — choose a logging level for your developer key](/img/roles/my-workspace-logging-choice.png)

- **Keep billing-only logging** keeps usage and billing logs.
- **Enable full logging** lets Logos store requests and responses for this key. Logos can use this content in benchmarks.

Logos saves the choice for you and the team shown in the dialog. A different team has a separate choice.
Select **Decide later** to open the key and make your choice the next time you open it.
To change the logging level later, select **BILLING** or **FULL** on the key card.

## AI Tools

Open **AI Tools** to connect an app to Logos. Select the app name to open its product page in a new tab.
Under **Coding tools**, select **Choose Claude Code** or **Choose OpenCode** to start the wizard.
Under **Chat apps**, select **Set up OpenClient** for the connection instructions.

![AI Tools — choose a coding tool or a chat app](/img/roles/ai-tools-step-tool.png)

### Coding tools

The wizard counts the tool selection as step 1. The step numbers change if the wizard skips a step.

#### 2. Team

Select the team whose API key the tool uses. The key controls model access and
billing. If you have only 1 key, the wizard skips this step.

![AI Tools — choose team](/img/roles/ai-tools-step-team.png)

#### 3. Model

For Claude Code 2.1.257 or later, keep **Use the Logos default (recommended)**.
You can then change models with `/model` during a session.
To use the same model for all aliases, select that model in the wizard.

For OpenCode, select a default model. The command keeps an
existing default in `opencode.json`. If the key permits only 1 usable model,
the wizard skips this step. In the desktop app, select the model after you connect.

![AI Tools — choose model](/img/roles/ai-tools-step-model.png)

#### 4. Install

Select **macOS**, **Linux** or **Windows**. If you already have the tool,
select **Continue**. Otherwise, follow the instructions for your operating system.

![AI Tools — install](/img/roles/ai-tools-step-install.png)

#### 5. Connect

The commands and configuration files in this step contain your API key.
Keep them private.

For Claude Code, select **Copy command** and run the command in your terminal.
Use `claude-logos` to start a Logos session. The wrapper leaves your usual
`claude` configuration unchanged.

![AI Tools — connect Claude Code](/img/roles/ai-tools-step-connect.png)

For OpenCode, make a backup of your configuration file.
Use the **Terminal** command to add or replace the Logos provider in `opencode.json`.
For JSONC or an existing `providers.logos` entry, edit the configuration file manually.
To create a new file, select **Download config**. Restart OpenCode after you save the file.

![AI Tools — connect OpenCode](/img/roles/ai-tools-opencode-connect.png)

#### 6. Verify

For Claude Code, run the command under **Check the connection**.
On macOS and Linux, use `claude-logos --check`. On Windows, use the PowerShell
command that the wizard shows.

For OpenCode, select a model under **Logos LLM Platform**. Send a short prompt and check the reply.

![AI Tools — verify](/img/roles/ai-tools-step-verify.png)

### OpenClient

1. In the OpenClient guide, select **Copy URL**.
2. In OpenClient, open **Settings** and paste the URL into **Server URL**.
   Keep the `/openai` suffix. OpenClient adds `v1/` to the search paths.
3. In Logos, open [My Workspace](#my-workspace) and select **Copy key** for your team.
4. In OpenClient, paste the key into **API Key (Optional)**. Logos requires this key.
5. Select **Test Connection**. If the test succeeds, select **Save**.
6. Select a model and send a short message to test the chat.

![AI Tools — OpenClient server URL and connection instructions](/img/roles/ai-tools-openclient.png)

To use [web search](../user/api-usage.md#web-search-in-openclient), follow these steps in OpenClient.

1. In **Settings**, under **Web Search**, select **Load Available Tools** or **Refresh Tools**.
2. Make sure that **Search Tool** shows `logos-search`.
3. Start a chat with a model that supports function calls.
4. Select **+** and then the globe to enable web search.

To select a different tool in Logos, select **All tools** in the OpenClient guide.
