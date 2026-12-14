# Actor-kind inventory

The [ratchet specification](fleet-standard.md#actor-kind-refusal-ratchet) defines the five columns and when a row changes.

```tsv
# Kind	Key	Ground	Resource	Reason
operation	connections_key_add	4	Connection secret key	Accepts the key value that would otherwise enter model context.
operation	connections_token_create	4	Gateway connection token	Returns the new token value once.
operation	design_unsealed_select	3	Unsealed design selection	Keeps the selection out of agent runs, where the designer or writer of the task could select its own draft; a holder of Fleet owner authority calls it directly.
operation	hosts_register	4	Host credential	Can mint and return a host secret.
operation	hosts_rotate_secret	4	Host credential	Returns the replacement host secret.
operation	local_agent_connect	4	Local agent connection token	Can return a setup command containing a freshly minted token.
operation	service_grant_take	4	Cloudflare service credential	Returns a machine's freshly provisioned credential directly to the holder.
operation	task_accept	3	Human result acceptance	Keeps the selected result from being accepted by the producing execution.
operation	task_reopen	3	Human result review	Keeps an execution from reopening its own retained result.
operation	telegram_link_code	4	Telegram identity link	Returns a one-time code that can link a Telegram chat to the Fleet identity.
site	access.go accessSubmitLoginCode q.agent != "" || q.host != nil || q.caller != nil || q.person == nil || q.r == nil || q.r.URL.Path != "/api/ops/access_onboard" [75cb0c6c335333b4]	4	Subscription login code	Keeps the one-time code on the protected browser intake path and out of model context.
site	agent_context.go sessionStart given["projectId"] || q.person == nil || q.agent != "" [d77237344de6fe33]	legacy	Conversation project selection	Disallows the direct caller's projectless default for runs even when the resource permits it.
site	agent_context.go sessionStart q.agent != "" [81ef8c5dbe3af928]	legacy	Project profile selection	Applies the configured role check only to agent callers.
site	agent_context.go sessionStart q.person != nil && q.person.MachineProjects != nil && q.agentRunProject == "" [b5c1190bc2fdbc5a]	legacy	Task conversation placement	Requires named task bindings and excludes placement options for direct machine operators.
site	agent_hub_mcp.go scopedPerson cp.MachineProjects != nil [e3d1e02f934a8a99]	1	Outside-agent read project scope	Narrows a managed credential's database scope to the selected project within its current grant.
site	agent_tools.go bindAgentProject (project != "" || sessionProject != "") && q.person != nil && q.person.MachineProjects != nil [5c19e10a4a52652c]	1	Run project and task binding	Prevents use of a machine credential's project grant when the execution and conversation bindings disagree.
site	agent_tools.go sessionSettingsAccess q.agent != "" || fullAccess(q.person) || (s.ProjectID != "" && mayAccessProjectID(q.person, s.ProjectID)) || (s.ProjectID == "" && s.DirectedBy == q.person.Email) [5a902b5b97e51e02]	1	Conversation settings	A bound execution may change its conversation. Direct callers need the project or the private conversation grant.
site	agent_turn.go agentSubmitFrom q.agent != "" || q.caller != nil || (q.person != nil && (q.person.machine() || isManagedMachinePrincipal(q.person))) [024f0138e0605efe]	non-refusal	Bot conversation message provenance	Records automated senders so Pause can hold their messages (T-FLT-771 owner decision, 2026-12-09).
site	agent_turn.go taskRunScopeAllowed target.MachineProjects == nil && (!coversProjectGrants(sender, target) || hasRole(target, "architect") && !hasRole(sender, "architect") || hasPersonalLab(target) && sender.Email != target.Email) [9db77ba2923eb828]	1	Task conversation run grants	Managed credentials have the explicit project grant. Other principals may also have broader project, architect or personal Lab grants that the sender must cover.
site	apps.go appRunCheck q.caller == nil [9a92fdb5890ec826]	1	Project app callback	A callback must use the origin registered for the app that owns the run.
site	apps.go appsPing q.caller == nil [7e92a396c3e7dc46]	1	Project app connection	A probe must identify a credential bound to the queried app and project.
site	apps.go projectAppAsk q.caller != nil [f5194fe2201d10bb]	1	Project app registration	A pipeline app credential has no grant to register another app.
site	apps.go projectAppKeyTake q.caller != nil [f5194fe2201d10bb]	1	Project app key	A pipeline app credential has no grant to retrieve another app credential.
site	apps_edge.go appsEdgeSetup q.caller != nil [f5194fe2201d10bb]	1	Project app edge access	A pipeline app credential has no grant to change its Access policy.
site	audit.go auditChange q.agent != "" && q.person != nil [34fe759c8d0e5ff5]	non-refusal	Operation audit record	Records the actor and the director on whose behalf the run acts.
site	bots_runtime.go botTaskLinkOp q.agent != "" [2dcac94177c6b896]	1	Bot task link	Verifies the bot's binding to the run before it changes the link.
site	connection_gateway.go connSnapshot project, email := deref(t.ProjectID), deref(t.DirectedBy) / project != "" && personEmail.MatchString(email) && !mayAccessProjectID(person(email), project) [4d0a466631b7c012]	1	Gateway token project scope	Removes a roster person's project-scoped token from the published snapshot when their project grant ends.
site	connection_keys.go mayAnswerKeyRequest return q.agent == "" && fullAccess(q.person)	4	Connection key request	Uses the dedicated authority for the secret intake workflow.
site	definitions_write.go appendRevisionWithDraft q.agent != "" [893c0a557f249415]	non-refusal	Definition revision audit record	Attributes the revision to its producing execution.
site	definitions_write.go appendRevisionWithDraft q.person == nil && q.agent == "" [0b7ed4618a4a3fd6]	non-refusal	Definition revision audit record	Attributes revisions without an acting person or execution to the system.
site	definitions_write.go draftOwner q.agent != "" [ea582dcc091f79b0]	non-refusal	Definition draft ownership	Uses the execution identity to keep drafts from distinct runs separate.
site	design_renderer_readiness.go getDesignRendererReadiness !mayAccessProjectID(q.person, "fleet") || q.caller != nil && q.caller.ProjectID != "fleet" [56c03a7b9c890810]	1	Fleet renderer readiness	Prevents a credential granted to another project from reading Fleet renderer evidence.
site	design_renderer_readiness.go getDesignRendererReadiness q.agent != "" [fc35566571f244d3]	1	Fleet renderer host probe	Requires the run to be bound to the Fleet project and the designated capture host.
site	design_verifier.go designVerifierCaller return configured != nil && configured.AccessCommonName != "" && strings.EqualFold(configured.AccessCommonName, q.r.Header.Get("X-Fleet-Person"))	1	Protected design verifier credential	Matches the request's authenticated identity to the verifier credential configured for Fleet.
site	design_verifier.go getDesignVerifierEvidence !designVerifierCaller(q) && (q.person == nil || !q.person.Owner) [9c2537704b30d5e1]	1	Protected design evidence read	Requires the configured verifier or Fleet owner grant.
site	design_verifier.go getDesignVerifierEvidence !designVerifierCaller(q) [1acf196e37f15d3d]	1	Selected design original bytes	Keeps protected source bytes scoped to the configured verifier credential.
site	design_verifier.go getDesignVerifierStatus FleetIdentityConfigured: designVerifierPerson(configured) && configured.AccessCommonName != ""	non-refusal	Protected design verifier status	Reports whether a credential is configured.
site	design_verifier.go observeDesignVerifier !designVerifierCaller(q) [aa08985ac152526e]	1	Protected design verifier observation	Prevents writes to the candidate verification record without the configured verifier grant.
site	host_read.go hostReadAuthority q.agent == "" [3a94cf2d1247155f]	1	Coordinator host counts	A run acts under its own project's grant: the installation belongs to project fleet, so a run of another project is refused even when its director has full access; a direct caller needs full access.
site	hosts.go notifyHolder q.agent != "" || q.person.machine() [84d0733cab60069b]	non-refusal	Subscription holder notification	Suppresses the direct-action notification for run and machine calls.
site	lab_decider.go decider e.RequestedBy != nil && *e.RequestedBy != "" && !personEmail.MatchString(*e.RequestedBy) [c40dc2d0497d9780]	non-refusal	Lab decision recipient	Routes a decision according to the experiment's recorded origin.
site	machine_pm.go currentMachineTaskDirector return p != nil && p.MachineProjects != nil && hasRole(p, "operator") && mayAccessProjectID(p, project), nil	legacy	Task direction	Requires a managed machine identity in addition to operator and project grants.
site	machine_pm.go machineRequestProfile q.person == nil || q.person.MachineProjects == nil [f8c358a9d6e11ec3]	legacy	Task conversation role selection	Applies project role restrictions specifically to machine callers.
site	machine_pm.go machineReviewStart q.agent == "" || q.person == nil || q.person.MachineProjects == nil || given["taskId"] [906f75e5d7850f90]	1	Detached review placement	Binds the special review route to the creating run and its conversation.
site	machine_pm.go machineTaskConversation q.person == nil || q.person.MachineProjects == nil [f8c358a9d6e11ec3]	legacy	Task conversation mutation	Applies task and detached-review constraints differently by actor kind.
site	main.go authorize p == nil && c.AccessCommonName != "" && strings.EqualFold(c.AccessCommonName, email) [c8e001182e1dfb8b]	1	Legacy service credential	Maps the authenticated common name to its single roster entry.
site	main.go authorize p.AccessCommonName == "" || !strings.EqualFold(p.AccessCommonName, email) || !designVerifierRequest(q.person, q.r) [15475ec46f973da9]	1	Protected design verifier credential	Restricts the exact verifier credential to its configured route and operation.
site	main.go authorize q.person.MachineProjects != nil [dcaab580e884a7da]	1	Machine service credential binding	Prevents a caller from assuming the machine's grants through a different credential.
site	main.go personRow !personEmail.MatchString(p.Email) && (p.AccessCommonName == "" || p.Email == "" || strings.ContainsAny(p.Email, "@ \t\n")) [b90914da37b74f2f]	non-refusal	Roster identity configuration	Validates the identifier format and confirms that a service identity names its credential.
site	ops.go authorizeOp q.caller != nil && !appOps[name] [2d2a0ee8c8577c7f]	1	Project app operation grant	A pipeline app credential can invoke only the bounded project app surface.
site	people.go actor q.agent != "" [ea582dcc091f79b0]	non-refusal	Actor attribution	Records the actual agent run when a run initiated the operation.
site	people.go init Machine: p.machine()	non-refusal	People access read model	Displays whether a roster entry is a machine.
site	people.go machine return p.AccessCommonName != "" || !personEmail.MatchString(p.Email)	non-refusal	Roster identity classification	Identifies the configured credential kind for callers such as enrollment and display.
site	people.go peopleUpdate !personEmail.MatchString(out.Email) [cc3e58be7f5446d5]	non-refusal	Human sign-in roster target	Validates the email of the roster entry being changed.
site	people.go updateHuman p.Owner || p.AccessCommonName != "" [c67c7295ddb028d2]	1	Human sign-in roster target	Prevents the human roster editor from modifying the separately managed owner and service resources.
site	people_cloudflare.go peopleAccessSync !personEmail.MatchString(email) [678b7b8cc9357916]	non-refusal	Human sign-in access target	Validates the email whose access policy is being synchronized.
site	people_cloudflare.go prepareCloudflareRetry p != nil && (p.Owner || p.AccessCommonName != "") [aca5d87300c27e09]	1	Cloudflare human access binding	Prevents the human synchronization operation from applying its policy to a service or owner binding.
site	person_groups.go personGroups !p.machine() [bfe5e7e71432d5e6]	non-refusal	Group member picker	Lists the human roster entries that the owner can choose as group members.
site	person_groups.go changeGroupMember !personEmail.MatchString(email) [6fd5ba658c5034a9]	non-refusal	Group member address	Validates the email that identifies a group member.
site	person_groups.go changeGroupMember p == nil || p.machine() [84adfe72444e151c]	1	Human roster group membership	Requires a human roster entry as the member so a service credential cannot acquire human group access.
site	person_settings.go settingsEmail q.person == nil && q.agent != "" [0e7d1d49ef9058d7]	non-refusal	Personal settings subject	Resolves an execution’s acting principal when established request identity is absent.
site	person_visit.go personVisit q.agent != "" || (r.Record != nil && !*r.Record) [9c764db99c0656d3]	non-refusal	Visit timestamp	Reads the timestamp without recording a human visit for an automated read.
site	pipeline_run.go authorizePrimaryPipeline q.caller != nil [3cf276ce4d3820c8]	2	Primary pipeline and task binding	Requires the project app configuration to permit the selected pipeline.
site	pipeline_run.go startRun q.caller != nil [c501e24a33c8ee8e]	1	Project app pipeline binding	Prevents an app credential from running an unapproved pipeline.
site	pipelines.go requester q.caller != nil [c554f87987e9431a]	non-refusal	Pipeline run requester	Records the app identifier for an app-originated run.
site	presets.go sessionPresets unavailable == "" && q.agent != "" && !profileInRoles(settings, profileID) [5184e0ca69d02378]	legacy	Project preset availability	Mirrors the agent-only role restriction on the start path.
site	problems.go problemUpdateOp WakeOwner: q.agent == ""	non-refusal	Problem wake routing	Avoids waking the owner for a run-originated Problems update.
site	product_choice.go configureProductChoice person == nil || person.machine() || !mayAccessProjectID(person, ask.ProjectID) || len(choice.UnsealedArtifacts) > 0 && !person.Owner [cf5d6ca0b5d2971a]	legacy	Product choice routing	Rejects an explicitly addressed machine despite the project grant.
site	product_choice.go productChoiceDefaultRecipient person == nil || !person.machine() [4e65a6b3c53f842c]	non-refusal	Product choice routing	Uses the Fleet owner for a non-bot default or looks up the machine-directed task's managing bot.
site	product_choice.go productChoiceDefaultRecipient mayWriteProject(person) && mayAccessProjectID(person, deref(task.ProjectID)) && !person.machine() [f722388e1d4ade2a]	non-refusal	Product choice routing	Routes through the bot's eligible human director or falls back to the Fleet owner.
site	project_access.go isManagedMachinePrincipal return p != nil && p.MachineProjects != nil	non-refusal	Managed enrollment scope	Identifies whether the request principal has a managed credential grant so its bound project can be replayed.
site	project_access.go refreshRequestAccess q.caller != nil [da942d50d358f0bf]	1	Project app access refresh	Keeps refreshed project access inside the app's assigned grant.
site	project_access.go resolveAccessQuery !serviceGrantName.MatchString(email) [359b4045660ffe75]	1	Authenticated credential binding	A credential-shaped name must resolve through its active managed enrollment.
site	project_checkout.go projectPrepareCheckout q.agent != "" [5c047d78772c52fd]	non-refusal	Checkout job result attribution	Links the host job and its readiness result to the initiating agent conversation.
site	project_definitions.go projectWrite create && q.agent != "" [9c3af7905722d269]	non-refusal	Project creation attribution	Records creation in the calling execution's project context.
site	projects.go init q.caller != nil [324bac1edfbd9138]	1	Project app run read	Prevents an app credential from reading pipelines owned by another requester.
site	publishing.go resolvePublishingTarget q.agent == "" [b50dba5028497fa6]	legacy	Publishing veto	Allows a direct caller to resume a vetoed merge through a path excluded for runs.
site	publishing_ci.go publishingRerunFailed q.agent != "" && q.agent != "execution:"+executionID [0e2f17fcc15bdeef]	1	CI recovery source execution	Prevents a run from spending a different execution's recovery authority.
site	search.go init q.person != nil && q.agent == "" [bc7775ba198e29ae]	non-refusal	Search preferences	Selects direct-person preferences for search and uses the run's context for agent calls.
site	service_grant.go serviceGrantScopeValid return idPattern.MatchString(project) && serviceGrantName.MatchString(name)	non-refusal	Machine grant resource name	Validates the project and service grant identifiers supplied to the operation.
site	service_grant_machine.go serviceGrantManagedLock !serviceGrantName.MatchString(name) [4511d9746aa97b50]	non-refusal	Machine grant resource name	Validates the grant resource key before it can be locked and loaded.
site	service_grant_machine.go serviceGrantSecretFile root == "" || !serviceGrantName.MatchString(g.Name) || !serviceGrantUUID.MatchString(deref(g.QuestionID)) [926f4dbc548e0d5c]	non-refusal	Machine grant credential file	Validates the persisted grant identity before deriving its secret-store path.
site	service_grant_machine.go serviceGrantTake q.agent != "" [71600774200905f6]	4	Cloudflare service credential	Keeps freshly provisioned credential values out of model context.
site	sessions.go sessionRunSettingsAccess q.agent != "" || fullAccess(q.person) || s.DirectedBy == q.person.Email [0f9a561f561b6f93]	1	Conversation placement and private subscription	A bound execution uses its conversation grant. Other callers need its settings holder or administrator grant.
site	task_blockers.go questionAnswerAuthority q.agent != "" [5ecb8b5d105540b3]	3	Question answer and task failure triage	Prevents the asking or producing execution from settling its own work.
site	task_failure_triage.go telegramRoomQuestionSendAllowed creator == nil || creator.machine() [4485fb449c50117e]	non-refusal	Telegram failure notification	Chooses notification behavior based on whether the task creator has a personal link.
site	task_lifecycle.go deliverTaskReply !authorized || (serviceGrantName.MatchString(s.DirectedBy) && (t.ID == "" || s.TaskID != t.ID)) || (t.ID != "" && deref(t.ProjectID) != s.ProjectID) || firstString(deref(question.ProjectID), s.ProjectID) != s.ProjectID || firstString(s.DeliveryID, s.TaskID, taskID) != taskID [213ac6f0eab49e04]	legacy	Task answer delivery	Requires matching task bindings specifically for machine directors before delivering the retained answer.
site	tasks.go checkHumanAcceptance entry := q.peopleSnapshot().person(p.Email) / entry != nil && entry.machine() [b8625296143bab07]	2	Task result acceptance roster check	Enforces the same human acceptance setting against the roster credential when the caller resolves as a person.
site	tasks.go checkHumanAcceptance p == nil || q.agent != "" || by == deliveryActor || p.machine() [66cc82dfe0c9a774]	2	Task result acceptance	Enforces the resource owner's human acceptance setting and excludes the delivery actor.
site	task_create.go taskCreateOp Held: q.agent != "" || (q.person != nil && q.person.MachineProjects != nil && r.Held == nil) || (r.Held != nil && *r.Held)	legacy	Task hold on creation	Holds agent-created work by kind regardless of a hold setting.
site	tasks.go init q.hubFleet != nil || q.agent != "" [4d6e0edc60db5b4f]	non-refusal	Task acceptance request	Resolves retained delivery and project auto-acceptance policy for an agent request.
site	tasks.go init q.person != nil && q.person.MachineProjects != nil [b9e85b56d58a05b3]	non-refusal	Task edit audit record	Records the machine actor rather than copying edited task values to the audit.
site	tasks.go insertTask q.agent != "" [c836d8b48c9c2ded]	1	Bot task creation	Checks the creating run's current authority to write under the named bot.
site	telegram_card_copy.go telegramAnswerHistory p.machine() [70f999a36a6dc379]	non-refusal	Telegram answer history	Labels recorded machine actors in rendered decision history.
site	telegram_decisions.go telegramDecisionPerson candidate := people.person(director) / candidate != nil && !candidate.machine() [f11ff38b97a0ef05]	non-refusal	Telegram decision recipient	Chooses a person with a possible chat link as the recipient.
site	telegram_decisions.go telegramDecisionPerson deref(row.AddressedTo) == "" && row.TaskDirector != "" && row.Holder == row.TaskDirector && p != nil && p.machine() && data.Approval == nil [6235289772b198dd]	non-refusal	Telegram decision recipient	Routes an unaddressed machine-directed decision to the owner's linked Telegram identity.
site	telegram_notify.go telegramNotifyTap p == nil || p.machine() [b4b168cbcefbb231]	1	Telegram notification callback	Rejects a notification tap without the linked recipient identity.
site	triggers.go manages q.agent != "" [8a6cb3e90fa4261e]	1	Conversation and bot trigger settings	Checks the authenticated execution’s authority over the exact conversation or bot it uses.
site	tx.go databaseScopeOf p != nil && p.MachineProjects != nil [b29dbbdd654447e6]	1	Database project scope	Uses the credential's exact resource grant to isolate rows by project.
site	uploads.go uploadBegin q.caller != nil [314997ba8294c89f]	non-refusal	Artifact upload route	Returns the part path for the credential's ingress route.
site	youtrack_comments.go youtrackCommentCaller q.agent == "" [2743a53e69bfc37a]	1	YouTrack reviewer or PM grant	Binds direct users to the reviewer grant and runs to the registered PM bot.
site	youtrack_task_create.go taskYoutrackProject deref(r.ProjectId) != "" || q.agent == "" [7d390439c78147ff]	non-refusal	YouTrack task project binding	Uses the current execution project when an agent omits the project.
site	youtrack_task_create.go taskYoutrackProject q.agent != "" [bef1be0aace7309c]	1	YouTrack bot task creation	Checks the run's binding to the bot before creating work.
```
