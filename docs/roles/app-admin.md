---
title: App Admin
---

# App Admin

The App Admin role (`app_admin`) manages users, teams and keys. A [Logos Admin](logos-admin.md#users) assigns this role in Logos. Ownership grants management access to a specific team.

The UI shows the role badge "App Admin" in the header menu.

## Account settings

Open the user menu and select **Account settings** to manage your personal passkeys.
Follow the shared [account settings procedure](app-developer.md#account-settings).

## Models

This page shows the model catalogue of the deployment: the name, the
description and the capabilities of each model. App Admins see the list. They
do not see the operator controls for each model (weights, aliases, add and
delete).

Use **Active models** to browse the catalogue. Use **Model requests** to request a model for your team.
Enter the Hugging Face repository name, select your team, and select **Vote for this model**.

![Models page](/img/roles/app-admin-models.png)

## Users

This page shows active users in the teams you own. It shows only their membership in those teams.
You can create App Developers and assign them to your teams.
Only a Logos Admin can change the name or email address of an existing user.

![Users page](/img/roles/app-admin-user-management.png)

Select **New User**. Enter the name and email address of the user. Select the teams and select **Create**.
The **User Created!** dialog shows the username. The user can see their developer keys in **My Workspace**.
If you do not select a team, Logos creates a key when the user joins a team.

![User Created! dialog with the username and instructions for the user](/img/roles/app-admin-user-created.png)

## Teams

This page shows the teams, their owners and their members. For the teams that
they own, App Admins can create teams, add members and manage the API keys of
the team.

![Teams page](/img/roles/app-admin-team-management.png)

When you open a team, the page shows the detail view of the team. Owners and
Logos Admins see all the tabs that follow. Other members see only
**Overview** and **Members**.

### Overview

This tab shows the number of members, the active keys, the permitted models
and the privacy of the team. **Privacy** shows where the requests of the team can run.
The tab also shows the monthly cloud costs of the members. **Monthly Member Budget** shows the
shared limit. **Key Budget / Month** shows the default for keys without an individual limit.

In this example, the team reduced the shared limit to $0 after members spent $0.48.
**Unlimited** applies only to the default for each key. The shared limit still blocks
cloud requests from personal keys, except for providers with a separate budget.

![Team detail — Overview](/img/roles/team-detail-overview.png)

### Members

When you open your own developer key, Logos can ask you to [choose a logging level](app-developer.md#choose-a-logging-level).

Open **Members → Import CSV** to add people to this team. **Add Member** remains available for a single account. The tab also shows owners and each person’s budget and rate-limit overrides.

![Team members and the Import CSV action](/img/roles/team-detail-members.png)

To add one person, select **Add Member**. Select a user from a team you own.
For an account outside these teams, enter the full email address and select **Add as member**.

![Add Member with the email address of an existing user](/img/roles/team-add-member.png)

To add an owner, select **Add Owner**. Enter the full email address of an App Admin or Logos Admin.
Select **Add as owner**. Only a Logos Admin can promote an existing member to owner.

![Add Owner with the email address of an administrator](/img/roles/team-add-owner.png)

For a CSV import, select **Import CSV**.

Choose a file, map the first name, last name and email columns, and select the rows to import. Existing accounts are matched by email, including Keycloak accounts. A repeated row leaves the membership and its developer key in place. Membership grants no global role or ownership.

![Mapped CSV rows and the selected team](/img/roles/team-members-csv.png)

In **Users → Import CSV** you can also choose one target team, map a team name column for assignments across teams, or import users without teams. Each team name must match an existing team you manage. An unknown team fails that row and other valid rows can still succeed. New users receive the App Developer role.

### Application Keys

This tab shows the application (service) keys of the team. You can create,
rotate and revoke keys. You can also set limits and model permissions for each
key. A key has an environment name (free text, up to 64 characters, for
example `staging-eu`) and an environment type: Production, Test, Development
or Other. The name labels the key and gives it its name; the type sets the
queue order, see below. A team can have one active key per environment name. Application keys do not use the shared member budget.

In **Edit key**, leave **Budget Limit (USD)** blank to use the **Default Key Budget**.
Enter `0` to block cloud requests from this key. **Budget Used** shows the source of the limit.

Select **Show permissions** next to a key to see which models it can use and which providers serve each model.
In **Members**, expand a developer key to see the same list.

![Application Keys with the reachable models and providers expanded](/img/roles/team-detail-application-keys.png)

#### API Key Model Permissions

The model and provider permissions of the team are the default for the API
keys of the team. The defaults include synced cloud models if a [Logos Admin enables automatic access](logos-admin.md#teams) for the team and provider.
Custom grants may include other catalog entries within the team’s privacy setting.

| **Override Team Permissions** | Models and providers that the key can use |
|-------------------------------|-------------------------------------------|
| Off | The key uses the team permissions. If the team permissions change, then the key permissions also change. |
| On | The key uses its own providers and models. You can select providers and models that the team permissions do not include. |

Use custom permissions for a key that needs more models than the team
default, for example a production key. A team owner can set custom
permissions on each key of the team. If you remove models or providers from
the team permissions, then the custom permissions of the keys do not change.
If you remove a provider from a key, then the key also loses the models of
that provider.

In **Application Keys**, select **Edit key**. For a member’s developer key,
select **Edit dev key** in **Members**. Turn on **Override Team Permissions**
and choose the grants for this key.

- **All local providers** includes current and future shared local workers. Select
  models or aliases for those workers. Third-party hardware needs a separate
  grant. A reserved worker also requires an explicit grant for the team.
- Select a cloud provider and enable **Allow all synced models** to include its
  current and future synced models. A model served elsewhere still needs a
  grant there. A manually added deployment needs its own grant until a sync
  confirms it.
- **Individual models** applies to all selected providers that serve each
  checked model. Turning off automatic access keeps your individual selections.

Select **Save Changes**. Use **Show permissions** to verify the resulting models
and providers.

![Key override with all local providers, one cloud provider’s synced models and an individual model](/img/roles/team-detail-key-permissions.png)

The key settings also show an **Aliases** list. An alias grant on a key works
like an alias grant on the team (see [Alias Grants](#alias-grants)). The key can use the
model that has the alias now, through the providers of the key. If you remove
a provider from a key, then the key keeps its alias grants.

In the key settings, the model list shows all models that the selected
providers serve. The **Models** page shows the models that you can use now.

### Repositories

This tab shows the GitHub repositories that contain the applications of the
team. Owners link a repository URL, a branch and optional path filters. For
private repositories, owners can paste a read-only deploy key. Only one workflow analysis per repository can be in progress at a time.
**Automatic workflow analysis** is on by default. It includes the repository in the first analysis, nightly refresh checks, and bulk analyses. The nightly check analyses a stable GitHub release published after the last successful analysis, if its commit is on the linked branch. Without a new release, it checks a changed linked branch after 30 days since the last successful analysis by default.
Clear the checkbox to cancel queued automatic analyses. Analyses that already started can finish.
Use **Queue agent analysis** to request one analysis at any time. The coding agent has a separate setting.

![Team detail — Repositories](/img/roles/team-detail-repositories.png)

#### Enable the Coding Agent

Repository analysis uses read-only access. The coding agent can also change
files and create pull requests after a repository owner requests work on GitHub.

1. Give the configured agent account access to the repository on GitHub.
2. Select **Edit repository link** for the repository.
3. Select **Enable LogosOSSAgent for this repository**.
4. Enter the **Build and test command** that the agent must run from the repository root.
5. Optionally enter **Repository instructions** for the tools and conventions of the project.
6. Select **Save**.

![Team detail — Repository coding agent settings](/img/roles/team-detail-repository-agent.png)

The example enables the coding agent and disables **Automatic workflow analysis**.
The **Branch** is the base for new issue work. The command runs without
credentials or internet access. The required tools and dependencies must exist
in the agent image or in the workspace cache (see below). A failed command
permits only a draft pull request.

Assign an issue or pull request to the agent on GitHub to request work.
You can also request a review or mention the agent in a comment.
The agent checks enabled repositories every 2 minutes. Analysis deploy keys
remain read-only and do not give the coding agent access.

The list shows **Coding agent: Enabled** when the option is active.
Clear the option and select **Save** to stop new requests.
Queued work and retries keep their saved repository and command.
If several teams enable the same repository, the oldest enabled link supplies
the settings. Linked repositories do not use Logos deployment workflows.

##### Agent Sandbox Permissions

Three settings in the coding agent section control access outside the
sandbox. Only a Logos Admin can change them:

| Setting | Effect |
|---|---|
| **Allow unrestricted internet access (HTTPS to any public host)** | If selected, agent sessions for this repository can reach all public HTTPS hosts. Logos then does not use the list of allowed network hosts. This setting is off by default. |
| **Allowed network hosts** | The HTTPS hosts that agent sessions for this repository can reach, for example to download toolchains. Write one host per line. If the list is empty, then sessions have no internet access. |
| **Let LogosOSSAgent comment on issues and pull requests during a session** | If selected, the agent can comment on issues and pull requests of this repository while a session runs. The comments use the GitHub account of the agent. |

The screenshot in [Enable the Coding Agent](#enable-the-coding-agent) shows
the settings as a Logos Admin sees them. An App Admin sees them in the
read-only block **Agent sandbox permissions** of the dialog. If a link has
these permissions, then the list shows, for example, **Network: 2 hosts** (or
**Network: Any public host**) and **Comments during sessions: Allowed**.

A host is a DNS name, for example `github.com`. A leading `*.` permits all
subdomains, for example `*.githubusercontent.com`. Logos refuses a scheme, a
port, a path, an IP address, `localhost` and a top-level wildcard such as
`*.com`. The list holds a maximum of 64 hosts. Logos always blocks private and
internal addresses.

Select unrestricted internet access only if a list of hosts is not
practical. The agent reads issues and comments that other persons write. If
the agent has unrestricted internet access, then such text can make the agent
send repository content or session data to a server. Also with this setting,
sessions can use only HTTPS on port 443 to public addresses, and only while
the session runs.

Changing the repository URL of a link resets the three settings, because they
were granted for the previous repository. Logos ignores the three settings in
the same save. To grant them for the new repository, edit the link again
after the save.

Every session on a linked repository also gets the following, independent of
the three settings:

- **Workspace cache.** `$LOGOS_CACHE_DIR` (`/cache`) keeps toolchains and
  downloaded dependencies between the sessions of a workspace. The build and
  test command can read it, but it still runs without credentials or internet
  access.
- **GitHub reads.** The command `logos-github` in the session reads issues
  and pull requests of the repository. With the comment permission it also
  posts comments, for example to claim an issue as the contribution guide of
  the repository asks.
- **Fork.** If the agent account cannot push to the repository, the agent
  pushes to its own fork and opens the pull request from there.
- **Closing references.** The pull request closes the issues that the agent
  names, but only open issues that are assigned to the agent account.
- **Model disclosure.** Every comment, review and pull request description of
  the agent names the model that wrote it.

An App Admin sees the two settings read-only in the edit dialog, as
**Network access** and **Comments during sessions**. To change them, ask a
Logos Admin. The list shows **Network: N hosts** if the repository permits
hosts, and **Comments during sessions: Allowed** if the agent can comment.

### Workflows

This tab shows the latest AI-workflow analyses for the linked repositories of
the team. It shows Mermaid diagrams of the flows that the analysis found, and
the LLM calls of each flow. Owners and Logos Admins
can **edit** the Mermaid diagram of a workflow. Later analyses keep that edit.
If the agent draws a different diagram, the tab shows an **Agent update** next
to the edit. Then you can select **Accept** for the proposal or **Keep mine**.

Each step has a number. The same number is on the diagram node of the step
and on the call in the list. Move the pointer over a node to mark its call,
or over a call to mark its node. The **pending** chip above the list opens a
find bar. Use the arrows, **Enter** and **Shift+Enter** to go from one
undecided call to the next. Press **Escape** to close the bar.

Each call has one **SLO** field. It shows the SLO that runs. A call that
nobody has decided yet is marked yellow and shows `ux-background – default`.
The agent's suggestion is marked in the list as `– suggested`, and the link
**Use suggested SLO** takes it. Picking an SLO saves it at once: the suggested
one is an accept, any other one an override. A reviewed call can be changed in
the same way. The SLO of a step decides the queue tier, but the environment
type of the key does not change it.

A workflow has many **steps**, and every LLM call of a workflow is its own
step. The analysis agent names the step of every LLM call (a second call with
the same name becomes `name (2)`), and the tab lists the steps of each
workflow with their **tags**. A tag
is unique per team (lowercase kebab-case, at most 80 characters, for example
`summarize` or `summarize-2`). Each step has its own recommended SLO and
confirmed SLO. When you confirm a recommendation, Logos sets
the confirmed SLO of that call's step. A new step starts with the confirmed SLO of its call
site when you already accepted or overrode that call site. Only a confirmed step SLO decides the queue tier of a request. To use it, send the tag of the step as the
HTTP header `X-Logos-Workflow-Tag` (also accepted: `logos-workflow-tag`) in
each call of that step:

```python
client.chat.completions.create(
    model="...",
    messages=messages,
    extra_headers={"X-Logos-Workflow-Tag": "summarize"},
)
```

Logos reads the tag for the team of the key. Requests with an unconfirmed
step, an unknown tag or no tag are BACKGROUND traffic. Local batch jobs trail
all other BACKGROUND traffic. Inside a tier, application keys with the
environment type Production go first, then keys of type Test, then keys of
Logos admins, app admins and app developers (in that order; keys of type
Development or Other, and keys of the other key types, rank by their owner's
role), then service keys and other callers. Then the team priority that a
Logos Admin sets decides (higher first; a team without one counts as Default, 5),
and then the arrival time. Tiers and the attribution of
requests to steps apply to requests that the Orchestrator schedules (local
models). A named cloud model that the gateway answers directly is not queued
and not attributed. The tab does not edit tags or SLOs per step. They
come from the analysis and your review. After a new analysis, a step with
exactly the same name in the matched workflow keeps its tag and confirmed SLO.
A renamed step starts new, and re-ingesting the same session keeps the tags.
Logos can reuse the tag text of a deleted step later. Then code that still
sends the old tag may reach a different step.

A new analysis **proposes** changes and does not overwrite your decisions. If
it recommends what you already accepted or overrode for a call site,
Logos keeps your decision ("Kept from the previous analysis"). If it
recommends something different, the call site is **pending** again. The tab
then shows the earlier decision next to the new proposal ("Was accepted:
ux-critical · latency › quality › price"). A proposal takes effect only
after you review it. A decision stays valid through analyses that you
did not review. The tab shows the earlier decision, and Logos carries it over.
If a newer analysis arrives while the tab is open, Logos refuses the review of
an outdated proposal. Then reload the tab.

The analysis often cannot find which model a call site uses, because this
information is usually in the configuration and not in the code. Thus the
**Model** column is a picker. Select the model that the call site uses, or
leave the value **Unknown**. Later analyses keep your selection. If the model
has Likert profile ratings, the tab shows a spider chart next to it.

![Team detail — Workflows](/img/roles/team-detail-workflows.png)

### Models

This tab shows which catalogue models the team can use.

The **Team Models** table shows the models that have an individual grant.

#### Auto-Allowed Models

The **Auto-Allowed Models** section shows the models that the team can use without an individual grant.
A Logos Admin selects [**Allow all synced models**](logos-admin.md#teams) for a cloud provider of the team.
Then the section shows each model that Logos confirms in a sync with that provider.

- The **Auto-Allowed on** column shows the cloud provider that gives the access. The access applies only on that provider.
- If the provider gets a new synced model, then the section shows it. You do not change the team permissions.
- You cannot remove a model in this section. A Logos Admin clears the option for the provider.
- **Also granted individually** identifies a model that is also in the **Team Models** table.
  This model stays available if a Logos Admin clears the option.

If no cloud provider of the team has the option, then the tab does not show this section.

#### Alias Grants

The **Aliases** section is below the model list. An alias is a second name of a
model, for example `local-default`. An application can send the alias instead
of the model name. A Logos Admin can move the alias to another model. Then the
application uses the new model, and you do not change the application.

Each row shows the alias and, after the arrow, the model that has the alias now.
Use the switch of a row to grant or revoke the alias for the team. The change
applies at once.

- An alias grant gives access to the model that has the alias now. Requests
  can use the alias or the model name.
- If a Logos Admin moves the alias, then the access moves with it. You do not
  change the team permissions.
- If a Logos Admin removes the alias, then Logos also removes its grants.
- The team privacy setting and the provider permissions also apply to an alias
  grant. **Outside the team's privacy scope** identifies an alias whose model
  the team cannot use. You cannot grant this alias. You can revoke an existing
  grant.

![Team detail — Models with the Auto-Allowed Models and Aliases sections](/img/roles/team-detail-models.png)

#### Model Requests

The **Model requests** section at the bottom of the Models tab (above) lists
the models this team asked for first. The team's app admin accepts their
license agreements here; the Logos admin does not.

Select the icon under **License agreement** to open the agreement.
Read the license and the use policy if the repository provides one.
If you accept the terms, select the checkbox and then **Save**.

![Model requests — license agreement](/img/roles/team-detail-models-requests-license.png)

The icon shows the agreement's state: a check once it is accepted, a × for an
agreement you can accept now, a clock while the Logos admin's acceptance is
still pending, and a warning for a gated model.
The Logos admin handles access and the license of a gated model.

### Activity

This tab shows the live queue state of the team, the recent request log, the
token totals and the export function.
Under **Requests**, open **Everyone in this team** and type part of a requester’s name.
Select a result to show that person’s requests.

![Team activity with the request log filtered to one requester](/img/roles/team-detail-activity.png)

### Cloud Usage

This tab shows the charges of the cloud providers for the off-site traffic of
the team. Local models do not show here. For local models, see Activity.

![Team detail — Cloud Usage](/img/roles/team-detail-cloud-usage.png)

### Settings

This tab shows the monthly budget of the team, the default key budget and the
default cloud and local rate limits. An owner can also delete the team here.
The **Team privacy** section shows where the team’s requests can be processed. A Logos Admin can change it. See [Team privacy](logos-admin.md#team-privacy).

Under **Public stats** you decide whether the team appears on the public
statistics page (`/usage`). There you can also give the team a **Category**,
for example "Research" or "Teaching". The public page groups teams by this
label. Select an existing category from the list, explicitly create a new one, or
select **Uncategorized** to clear it. Select **Save Public Stats** to apply these choices.
This action does not change budgets or rate limits.
A confirmation appears after saving. The public page refreshes periodically, so
changes may take up to 30 minutes to appear with the default cache setting.

The **Average local requests by hour** chart counts arrivals routed to local Logos
workers, regardless of the response status. It excludes cloud requests and
requests with no known route. The chart is an exception to the Public Stats
setting: it counts all teams but does not identify individual teams or workers.
Other public usage figures still use only published teams.

The page’s time selector controls the chart. Each bar is the average for one
Berlin clock hour over the selected period. For example, 14:00 averages the
arrivals between 14:00 and 15:00, including occurrences with no traffic.
Only complete hours of recorded history at least 24 hours old are included.
Select **Include Logos Agent** or **Include benchmarks** to add that traffic.
Both options are off by default. This chart does not show GPU utilization.

![Public stats page with hourly local request arrivals](/img/roles/public-stats-hourly-load.png)

#### Cloud budgets

Each section has its own save button. You can change one section and keep unsaved changes in another section.

1. Under **Overall Team Limits**, set the **Monthly Member Budget (USD)** for all personal keys together.
2. Enter a monthly amount or select **Unlimited** to remove this limit.
3. Select **Save Team Limit**.
4. Under **Default Limits**, set the **Default Key Budget (USD)** for each key without an individual limit.
5. Select **Save Default Limits** to save this budget and any changes to the rate limits.

For either budget, enter `0` to block the cloud requests that use this budget.
**Unlimited** removes only the selected limit. Other limits still apply. Permitted local models stay available.

Under **Sponsored Providers**, select a cloud provider and enter a **Monthly cap (USD)** or select **Unlimited**.
Select **Add Provider Budget**. The separate budget replaces the shared member limit for this provider.
Each key still has its own limit.

![Team settings with a $0 member limit and an unlimited default key budget](/img/roles/team-detail-settings.png)

Provider batches do not reserve budget. At batch creation, Logos checks only costs that it already settled.
A provider batch counts against the budget only after it finishes and Logos settles its costs.
Thus, several batches can start with the same budget left and exceed the key or team budget.
See [Batch budget checks](../batch-processing.md#permission-ownership-and-budget-checks).

## My Workspace

This page is the developer view of the signed-in user. It shows the teams of
the user and the API keys of the user. You can create, rotate and revoke keys.
You can also set model permissions for each key. Every role that has at least
one team and one key can use this page.

![My Workspace page](/img/roles/app-admin-my-workspace.png)

## AI Tools

This is the same guided setup as for every other role. Select a coding
assistant, a team key and a model. Then install the assistant and connect it.
The page does not change with the role. For the step-by-step procedure, see
[App Developer → AI Tools](app-developer.md#ai-tools).

## Batches

This page is the OpenAI Batch API in the browser. Upload a `.jsonl` file, look
at the progress of the job and download the result file. For the server-side
process, see [batch processing](../batch-processing.md). The page is the same
for every role that can open it (App Admin and Logos Admin).

In **New batch**, select your developer key and an input file. If you need
help creating the file, select **Copy the batch setup prompt** under the file picker.
The prompt guides the agent through preparing the file and estimating costs
without submitting a batch.

The form counts requests per model and estimates the cost from recent
successful requests on the selected key. Automatic mode shows separate
estimates for provider batch and Logos replay. If any model lacks enough
history for a mode, its estimate is unavailable. Actual cost can be higher:
the estimate does not set a spending cap or reserve budget.

![Batches page with separate provider batch and Logos replay estimates](/img/roles/batches.png)
