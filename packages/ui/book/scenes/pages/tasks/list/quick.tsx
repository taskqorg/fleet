import { createMemo, createSignal, onSettled, Show } from 'solid-js';
import { Button, Composer, DetailHead, DetailSection, Empty, EntityPicker, PresetPicker, ProjectTile, TargetPicker,
  type CatalogueTreeNode } from '../../../../../src/index.ts';
import { ignoredProjects, projectCatalogue, projectFocus, presets, recentSessions, quickDraft,
  quickBot, quickTalkTargets, quickWasWoken, simulateQuickSend, simulateQuickWake, type QuickActor } from './quick-fixture.ts';
import { globalQuickPath, questionsQueue } from './questions/paths.ts';
import { BookLink } from './book-link.tsx';
import { bookClose, closeQuestionStep, bookGo, bookPath, isLiveEntry, projectTasks, quickConversation, quickPath } from './routes.ts';

type Origin = 'Inherited project' | 'Focused project' | 'Recent project' | 'Selected project';
type Selection = { id: string | null; origin?: Origin };
const globalSelections = new Map<string, Selection>();

const launcherFocus = 'global-new-conversation';
const recipientFocus = 'quick-recipient';
const newFocus = 'quick-new';
const returnRegions = ['.split-list', '.split-view > .detail', '[data-task-scroll]', '.draft-vl .vl'];

export function openGlobalTalk(from: string) {
  const [path, query] = from.split('?');
  const source = new URLSearchParams(query);
  const target = new URL(globalQuickPath, 'https://fleet.invalid');
  const project = /^\/projects\/([A-Z0-9]+)(?:\/|$)/.exec(path)?.[1];
  target.searchParams.set('mode', 'talk');
  if (project) target.searchParams.set('in', project);
  const role = source.get('role');
  if (role === 'reader' || role === 'denied' || source.get('talk') === 'denied') target.searchParams.set('talk', 'denied');
  else if (source.get('talk') === 'empty') target.searchParams.set('talk', 'empty');
  const bot = source.get('bot');
  if (bot === 'asleep' || bot === 'busy') target.searchParams.set('bot', bot);
  bookGo(target.pathname + target.search, launcherFocus, { questionsEntry: true }, returnRegions);
}

export default function Quick(props: { path: string }) {
  const path = props.path.split('?')[0];
  if (path === '/conversations/new') {
    const params = new URLSearchParams(props.path.split('?')[1]);
    return params.get('mode') === 'talk' ? <Talk /> : <Start />;
  }
  return <article class="detail" data-ui="detail">
    <DetailHead title="Preview conversation" onClose={() => bookClose(quickPath)} />
    <p>{(isLiveEntry() && history.state?.quickMessage) || 'Open Quick Start to simulate a message.'}</p>
    <BookLink to={projectTasks} label="Open Fleet Project Tasks" icon="list" focus="quick-thread-to-tasks" />
  </article>;

  function Talk() {
    const params = new URLSearchParams(props.path.split('?')[1]);
    const denied = params.get('talk') === 'denied';
    const empty = params.get('talk') === 'empty';
    const actor: QuickActor = denied ? 'fixture-reader' : 'fixture-operator';
    const requestedBot = params.get('bot');
    const [woken, setWoken] = createSignal(quickWasWoken(actor, quickBot.code));
    const bot = () => requestedBot === 'busy' ? 'busy' : requestedBot === 'asleep' && !woken() ? 'asleep' : 'awake';
    const targets = createMemo(() => denied || empty ? [] : quickTalkTargets(bot()));
    const selectedOnReturn = isLiveEntry() ? history.state?.quickTalkRecipient : undefined;
    const [selected, setSelected] = createSignal<string>(selectedOnReturn ??
      targets().find(target => target.projectId === params.get('in'))?.id ?? targets()[0]?.id ?? '');
    const recipient = () => targets().find(target => target.id === selected());
    const project = () => recipient()?.project ?? 'No project';
    const draft = createMemo(() => quickDraft(actor, 'talk', recipient()?.projectId ?? '', selected()));
    const [receipt, setReceipt] = createSignal<{ key: string; label: string }>();
    const close = () => closeQuestionStep('/live');
    const pick = (id: string) => {
      setSelected(id);
      setReceipt(undefined);
      history.replaceState({ ...(isLiveEntry() ? history.state : {}), bookInstance: performance.timeOrigin, quickTalkRecipient: id }, '');
    };
    const startNew = (fromPm = false, focus = newFocus) => {
      const next = new URLSearchParams(params);
      next.set('mode', 'new');
      if (fromPm && recipient()?.action === 'preset') {
        next.set('in', recipient()!.projectId);
        next.set('role', 'pm');
        next.set('from', 'pm');
      }
      bookGo('/conversations/new?' + next, focus, { questionsEntry: true }, returnRegions);
    };
    const continueToConversation = () => {
      const target = recipient();
      if (!target?.path || (target.action !== 'open' && target.action !== 'queue')) return;
      bookGo(target.path, 'quick-open', {
        quickTalkEntry: target.path,
        conversationVisit: { origin: { source: props.path, label: 'Talk to' } },
      }, returnRegions);
    };
    let panel: HTMLElement | undefined;
    onSettled(() => {
      if (isLiveEntry() && history.state?.bookReturn) return;
      const frame = requestAnimationFrame(() => {
        const first = panel?.querySelector<HTMLElement>('[data-ui=target-picker] button') ?? panel;
        first?.focus({ preventScroll: true });
      });
      return () => cancelAnimationFrame(frame);
    });

    return <article ref={panel} class="detail new-conversation" data-ui="detail" data-quick-talk tabindex={-1}
      aria-label="Talk to" onKeyDown={event => {
        if (event.key !== 'Escape' || event.defaultPrevented || panel?.querySelector('.target-panel')) return;
        event.preventDefault();
        close();
      }}>
      <div class="pilot-detail-content stack">
        <DetailHead title="Talk to" onClose={close} closeLabel="Close Talk to"
          actions={<span data-book-focus={newFocus}><Button label="New conversation" name="New conversation" icon="plus" onClick={() => startNew()} /></span>} />
        <Show when={denied}><Empty text="Recipient access is denied for this preview reader." /></Show>
        <Show when={empty}><Empty text="No PMs or bots are available. You can still choose a preset in New conversation." /></Show>
        <Show when={recipient()}>{target => <>
          <div data-book-focus={recipientFocus}>
            <TargetPicker targets={targets()} value={selected()} onPick={pick} onNew={() => startNew(false, recipientFocus)} />
          </div>
          <DetailSection title={project()}>
            <p>{target().kind === 'bot' ? target().about.split(' · ')[1] : target().about}</p>
            <Show when={target().action === 'open' || target().action === 'queue' || target().action === 'wake'}>
              <span data-book-focus="quick-open"><Button
                label={target().action === 'wake' ? 'Simulate wake' : target().kind === 'bot' ? 'Continue in conversation' : 'Open conversation'}
                icon={target().action === 'wake' ? 'play' : 'messages-square'} kind="primary" onClick={() => {
                  if (target().action !== 'wake') return continueToConversation();
                  if (simulateQuickWake(actor, quickBot.code)) {
                    setWoken(true);
                    setReceipt({ key: draft().key, label: 'Simulation · HAL0 is awake in this preview.' });
                  }
                }} /></span>
            </Show>
            <Show when={target().action === 'preset'}>
              <span data-book-focus="quick-pm-preset"><Button label="Continue with Project PM preset" icon="arrow-right"
                kind="primary" onClick={() => startNew(true, 'quick-pm-preset')} /></span>
            </Show>
            <Show when={target().reason}><p class="muted">{target().reason}</p></Show>
          </DetailSection>
          <Show when={target().action === 'open' || target().action === 'queue'}>
            <Composer draftPersistence={draft()} placeholder={'Draft for ' + target().name}
              chipsLabel="Destination" chips={[
                { key: 'recipient', icon: 'messages-square', label: target().name, tip: 'Recipient' },
                { key: 'project', icon: 'folder-open', label: project(), tip: 'Project' },
              ]}
              onSend={message => {
                const current = target();
                if (current.action !== 'open' && current.action !== 'queue') throw new Error('Recipient unavailable.');
                const key = draft().key;
                const label = simulateQuickSend(actor, key, message, current.action === 'queue'
                  ? 'Simulation · Queued for ' + current.name + ' after its current turn.'
                  : 'Simulation · Draft rehearsed for ' + current.name + ' in ' + project() + '.');
                setReceipt({ key, label });
              }} />
          </Show>
          <p class="muted" role="status">{receipt()?.key === draft().key ? receipt()?.label :
            target().action === 'queue' ? 'Simulation only. Send rehearses a queued turn.' : 'Preview only. Any send or wake is simulated.'}</p>
        </>}</Show>
      </div>
    </article>;
  }

  function Start() {
    const params = new URLSearchParams(props.path.split('?')[1]);
    const globalEntry = params.get('entry') === 'global';
    const donor = params.get('mode') === 'new';
    const denied = donor && params.get('talk') === 'denied';
    const actor: QuickActor = denied ? 'fixture-reader' : 'fixture-operator';
    const [receipt, setReceipt] = createSignal<{ key: string; label: string }>();
    let panel: HTMLElement | undefined;
    const close = () => globalEntry ? closeQuestionStep(questionsQueue) : bookClose(bookPath);
    const origin = globalEntry && isLiveEntry() ? history.state?.bookFrom ?? '' : '';
    const draftKey = globalEntry ? 'pilot:global:' + origin : 'pilot:new';
    const rawProjects = projectCatalogue.slice(0,params.get('projects') === '120' ? 120 : 28);
    const inherited = rawProjects.find(item => item.id === params.get('in')?.toUpperCase());
    const allProjects = rawProjects.filter(item => !ignoredProjects.includes(item.id) || item.id === inherited?.id);
    const available = new Map(allProjects.map(item => [item.id,item]));
    const focused = params.get('focus') === 'none' ? [] : projectFocus.filter(id => available.has(id));
    const recent = params.get('recents') === 'empty' ? [] :
      [...new Set(recentSessions.map(session => session.projectId))].filter(id => available.has(id));
    const rank = (id:string) => focused.includes(id) ? focused.indexOf(id) :
      recent.includes(id) ? focused.length + recent.indexOf(id) : available.size;
    const ordered = allProjects.toSorted((a,b) => rank(a.id)-rank(b.id) || a.name.localeCompare(b.name) || a.id.localeCompare(b.id));
    const saved = (isLiveEntry() ? history.state?.quickSelection as Selection | undefined : undefined)
      ?? (globalEntry && origin && params.get('from') !== 'pm' ? globalSelections.get(draftKey) : undefined);
    const initialId = inherited?.id ?? focused[0] ?? recent[0] ?? null;
    const initialOrigin:Origin | undefined = inherited ? 'Inherited project' : focused.length ? 'Focused project' :
      recent.length ? 'Recent project' : undefined;
    const [selection,setSelection] = createSignal<Selection>(saved ?? {id:initialId,origin:initialOrigin});
    const [pickedPresets,setPickedPresets] = createSignal<Record<string,string>>({});
    const noProject = 'no-project';
    const project = () => available.get(selection().id ?? '');
    const applicablePresets = () => donor ? presets.map(item => ({
      ...item, unavailable: denied ? 'This preview reader cannot start conversations.' :
        item.id !== 'pm' ? undefined : !project() ? 'Choose a project for its PM preset.' :
        project()?.id !== 'FLT' && project()?.id !== 'ARC' ? 'No eligible PM preset for this project.' : undefined,
    })) : project() ? presets : presets.filter(item => item.id !== 'pm');
    const eligiblePresets = () => applicablePresets().filter(item => !('unavailable' in item && item.unavailable));
    const currentPreset = () => pickedPresets()[selection().id ?? noProject] ??
      eligiblePresets().find(item => item.id === params.get('role'))?.id ?? eligiblePresets()[0]?.id;
    const scopedDraft = createMemo(() => quickDraft(actor, 'new', selection().id ?? noProject, currentPreset() ?? 'no-preset'));
    const projectNodes:CatalogueTreeNode[] = ordered.map(item => ({
      id:item.id, label:item.name, sub:item.id, lead:<ProjectTile code={item.id} label={`Project code ${item.id}`} />,
    }));
    const byId = new Map(projectNodes.map(node => [node.id,node]));
    const noProjectOption:CatalogueTreeNode = {id:noProject,label:'No project',icon:'circle-slash'};
    const noProjectNodes = () => [noProjectOption];
    onSettled(() => {
      if (isLiveEntry() && history.state?.bookReturn) return;
      const frame = requestAnimationFrame(() => {
        const first = panel?.querySelector<HTMLElement>(params.get('picker') === 'open'
          ? '.pilot-project-picker .ep-panel input' : denied ? '[data-ui=detail-head] button' : '[data-ui=composer] textarea');
        first?.focus({ preventScroll: true });
      });
      return () => cancelAnimationFrame(frame);
    });
    return <article ref={panel} class="detail new-conversation" data-ui="detail" data-quick-new={donor ? "" : undefined} tabindex={-1} aria-label="New conversation"
      onKeyDown={event => {
        if (!globalEntry || event.key !== 'Escape' || event.defaultPrevented) return;
        event.preventDefault();
        close();
      }}>
      <div class="pilot-detail-content stack">
        <DetailHead title="New conversation" onClose={close} />
        <DetailSection title="Project">
          <EntityPicker label="Project" class="pilot-project-picker" value={selection().id ?? noProject}
            nodes={[...noProjectNodes(),...projectNodes]}
            field={{
              recents: recent.length ? [{id:'recent-projects',label:'Recent',icon:'history',children:recent.slice(0,3).map(id => byId.get(id)!)},...noProjectNodes()] : [],
              browseLabel:'Browse all projects', recentLabel:'Recent projects',
              context:selection().origin, rowHeight:48, initialOpen:params.get('picker')==='open',
              initialQuery:params.get('picker')==='open' ? params.get('q') ?? '' : '',
              renderValueIcon:node => node.sub ? <ProjectTile code={node.sub} /> : undefined,
              emptyText:'No projects match your search.',
            }}
            searchPlaceholder="Search by name or code"
            onChange={id => {
              const choice = { id: id === noProject ? null : id, origin: id && id !== noProject ? 'Selected project' as const : undefined };
              setSelection(choice);
              if (globalEntry && origin && params.get('from') !== 'pm') globalSelections.set(draftKey, choice);
              history.replaceState({ ...history.state, quickSelection: choice, bookInstance: performance.timeOrigin }, '');
            }} />
          <Show when={selection().id === 'FLT'}>
            <BookLink to={projectTasks} label="Open Fleet Project Tasks" icon="list" focus="quick-to-tasks" />
          </Show>
        </DetailSection>
        <DetailSection title="What are we doing">
          <PresetPicker presets={applicablePresets()} value={currentPreset() ?? null}
            onChange={id => setPickedPresets(previous => ({...previous,[selection().id ?? noProject]:id}))} />
        </DetailSection>
        <Composer draftPersistence={scopedDraft()} placeholder="Message"
          disabledReason={!currentPreset() ? 'No eligible preset is selected.' : undefined}
          onSend={message => {
            if (!donor) return bookGo(quickConversation, undefined, { quickMessage: message });
            const preset = eligiblePresets().find(item => item.id === currentPreset());
            if (!preset) throw new Error('No eligible preset.');
            const key = scopedDraft().key;
            const label = simulateQuickSend(actor, key, message,
              'Simulation · Start with ' + preset.name + ' · ' + (project()?.name ?? 'No project') + '.');
            setReceipt({ key, label });
          }}
          chips={[{key:'project',icon:'folder-open',label:project()?.name ?? 'No project',tip:'Project'},
            ...(currentPreset() ? [{key:'recipient',icon:'messages-square' as const,label:currentPreset()==='pm'?'Project PM':'Discuss',tip:'Recipient or preset'}] : [])]} />
        <p class="muted" role="status">{donor ? receipt()?.key === scopedDraft().key ? receipt()?.label :
          denied ? 'This preview reader cannot start a conversation.' : 'Preview only. Send rehearses a new conversation with the shown project and preset.' :
          'Sending creates a conversation inside this preview.'}</p>
      </div>
    </article>;
  }

}
