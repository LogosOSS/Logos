---
title: App Admin
---

# App Admin

The App Admin role (`app_admin`) manages the application for its people:
users, teams and keys. An App Admin does not change the platform-level
settings (providers, policies, billing, agent sessions). These settings stay
with the [Logos Admin](logos-admin.md). On the identity provider, an account
becomes an App Admin if the account has the OIDC role that is configured in
`KEYCLOAK_ROLES_APP_ADMIN` (see the
[installation guide](../admin/installation.md)).

The UI shows the role badge "App Admin" in the header menu.

## Account settings

Open the user menu and select **Account settings** to manage your personal passkeys.
Follow the shared [account settings procedure](app-developer.md#account-settings).

## Models

This page shows the model catalogue of the deployment: the name, the
description and the capabilities of each model. App Admins see the list. They
do not see the operator controls for each model (weights, aliases, add and
delete).

![Models page](/img/roles/app-admin-models.png)

## Users

This page shows the users of the deployment, with their role, teams and
status. An App Admin can create users and assign them to teams. An App Admin
can create only App Developers, and no higher roles. The name and email of an
existing user can only be changed by a Logos Admin.

![Users page](/img/roles/app-admin-user-management.png)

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
and the budget use of the members. It also shows the defaults that apply when a
key or a member has no individual limit.

![Team detail — Overview](/img/roles/team-detail-overview.png)

### Members

This tab shows the owners and the members, with budget and rate-limit
overrides for each person. Add or remove people here. If a Keycloak group is
linked to the team, then you cannot remove the members that Keycloak added.
Logos makes these members agree with the group at each login.

![Team detail — Members](/img/roles/team-detail-members.png)

### Application Keys

This tab shows the application (service) keys of the team. You can create,
rotate and revoke keys. You can also set limits and model permissions for each
key. A key has an environment name (free text, up to 64 characters, for
example `staging-eu`) and an environment type: Production, Test, Development
or Other. The name labels the key and gives it its name; the type sets the
queue order, see below. A team can have one active key per environment name.

![Team detail — Application Keys](/img/roles/team-detail-application-keys.png)

#### API Key Model Permissions

The model and provider permissions of the team are the default for the API
keys of the team. They are not a maximum.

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

In the key settings, the model list shows all models that the selected
providers serve. The **Models** page shows the models that you can use now.

### Repositories

This tab shows the GitHub repositories that contain the applications of the
team. Owners link a repository URL, a branch and optional path filters. For
private repositories, owners can paste a read-only deploy key. LogosOSSAgent
finds a newly linked repository automatically within a few minutes. To start
an analysis sooner, queue it on the same tab. You can queue only one analysis
at a time. Logos refuses a second request while an analysis is queued or runs.
Each night, LogosOSSAgent analyzes again each repository whose branch has new
commits. It does not analyze a repository that has no change.

![Team detail — Repositories](/img/roles/team-detail-repositories.png)

### Workflows

This tab shows the latest AI-workflow analyses for the linked repositories of
the team. It shows Mermaid diagrams of the flows that the analysis found. It
also shows recommendations for each call: the **SLO** and the **objective
priority** (the order of latency, quality and price). Owners and Logos Admins
can **edit** the Mermaid diagram of a workflow. Later analyses keep that edit.
If the agent draws a different diagram, the tab shows an **Agent update** next
to the edit. Then you can select **Accept** for the proposal or **Keep mine**.
Each call has one **SLO** field. It shows the SLO that runs. A call that
nobody has decided yet is marked yellow and shows `ux-background – default`.
The agent's suggestion is marked in the list as `– suggested`, and the link
**Use suggested SLO** takes it. Picking an SLO saves it at once: the suggested
one is an accept, any other one an override. A reviewed call can be changed in
the same way.

The **Application key** picker above the recommendations applies to every
change on the tab. The default is the key of the team with the
highest priority (usually the production key). Logos stores the key with the
review. The key does not change the queue order: the confirmed SLO of the step
decides the tier.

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

![Team detail — Models](/img/roles/team-detail-models.png)

### Activity

This tab shows the live queue state of the team, the recent request log, the
token totals and the export function.

![Team detail — Activity](/img/roles/team-detail-activity.png)

### Cloud Usage

This tab shows the charges of the cloud providers for the off-site traffic of
the team. Local models do not show here. For local models, see Activity.

![Team detail — Cloud Usage](/img/roles/team-detail-cloud-usage.png)

### Settings

This tab shows the monthly budget of the team, the default key budget and the
default cloud and local rate limits. An owner can also delete the team here.
If a Keycloak group is linked to the team, then the tab shows the name of the
group and no delete control. Only a Logos Admin can change or remove the link.
See [Logos Admin → Keycloak Group Links](logos-admin.md#keycloak-group-links).

Under **Public stats** you decide whether the team appears on the public
statistics page (`/stats`). There you can also give the team a **Category**,
for example "Research" or "Teaching". The public page groups teams by this
label. The field suggests the categories that other teams already use.

Provider batches do not reserve budget. At batch creation, Logos checks only costs that it already settled.
A provider batch counts against the budget only after it finishes and Logos settles its costs.
Thus, several batches can start with the same budget left and exceed the key or team budget.
See [Batch budget checks](../batch-processing.md#permission-ownership-and-budget-checks).

![Team detail — Settings](/img/roles/team-detail-settings.png)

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

In **New batch**, select an API key and an input file.
The form reads the model names from the file and shows an **Estimated cost**.
Set **Average response length (tokens per request)** to change the estimate.
The estimate uses standard token prices. It does not reserve budget, and actual costs can differ.

![Batches page](/img/roles/batches.png)
