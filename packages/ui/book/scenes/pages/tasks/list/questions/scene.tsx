import { createMemo, createSignal, For, Show } from 'solid-js';
import { Ago, ArtifactView, exact, Button, Composer, DecisionBlock, DetailHead, DetailSection, Empty, EntityCode, FilterBar, ListDetail,
  KvRow, MessageFiles, PickMenu, ProjectTile, QuestionCard, SortControl, TargetPicker, draftPersistence, type Target } from '../../../../../../src/index.ts';
import { NOW } from '../../../../../clock.ts';
import { projects, questions } from '../quick-fixture.ts';
import { bookGo, bookOpenContext, closeQuestionStep, hasQuestionOpener, historyChange } from '../routes.ts';
import { question720, question833, questionCases, recipientCases, type Case } from './fixture.ts';
import { globalQuickPath, questionsQueue, retryRecoveryPath } from './paths.ts';
import { recovery, retryRecovery, failRecovery, recoveryFiles, recoveryReceipt } from './retry-recovery.ts';
import { BookOnly } from '../book-tools.tsx';
import { linkedReview } from '../long-question.ts';
import { offeredQuestionPath, offeredQuestionReadReason, offeredQuestionResult } from '../results-catalogue/fixture.ts';

const launch = (to: string, focus: string) => bookGo(to, focus, { questionsEntry: true });
const questionURL = (path: string) => new URL(path, 'https://fleet.invalid');
const detailPath = (code: string, url = questionURL(questionsQueue)) => '/questions/' + code + url.search;
const reviewFor = (code: string) => recipientCases.find(item => item.code === code)?.recipientReview;
const [replies, setReplies] = createSignal<Record<string,{ answer: string; at: number }>>({}, { ownedWrite: true });

export function QuestionLink(p: { path: string; label: string; focus: string }) {
  return <a class="btn quiet" href={'#' + p.path} data-book-focus={p.focus} onClick={event => {
    if (event.button || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    launch(p.path, p.focus);
  }}>{p.label}</a>;
}

function Answer(p: { item: Case; role?: string | null; failure?: boolean; recover?: boolean; recorded?: boolean }) {
  const [failure, setFailure] = createSignal(0);
  const [openedFile, setOpenedFile] = createSignal<string>();
  const file = () => recoveryFiles.find(value => value.id === openedFile());
  const recoveryState = () => p.recover ? recovery() : undefined;
  const draftKey = () => 'connected-question:' + p.item.code + (p.recover ? ':recovery' : '');
  const pending = () => recoveryState()?.pending;
  let section: HTMLElement | undefined;
  let retryControl: HTMLElement | undefined;
  const addressed = () => p.role === 'unknown' ? undefined : p.item.addressed;
  const typed = () => p.item.kind === 'Decision';
  const editable = () => !!addressed() && (!p.role || p.role === 'recipient') && (!p.item.state || p.item.state === 'open') && !answered();
  const readState = () => ({
    denied: 'Access denied. Answering is unavailable.',
    reader: 'Read only. The answer action is unavailable.',
    agent: 'Read only for this agent. A person must answer.',
    other: 'You are outside the recorded audience.',
    unavailable: 'The question was unavailable.',
    unknown: 'The addressed role is unknown.',
  })[p.role ?? ''];
  const unavailable = () => p.role === 'denied' || p.role === 'unavailable';
  const receipt = () => p.recorded ? recoveryReceipt : recoveryState()?.receipt;
  const answered = () => (p.recover ? receipt() : replies()[p.item.code]) ?? (p.item.answer && p.item.answeredAt ?
    { answer: p.item.answer, at: p.item.answeredAt } : undefined);
  function submit(answer: string) {
    if (!editable() || (!typed() && !p.item.choices.includes(answer))) return;
    if (p.recover) {
      if (!pending()) failRecovery();
      return;
    }
    if (p.failure) {
      setFailure(1);
      return;
    }
    setReplies(rows => ({ ...rows, [p.item.code]: { answer, at: NOW } }));
  }

  const retry = () => {
    if (!editable()) return;
    retryRecovery(draftPersistence(draftKey()).read().trim(), () => {
      if (!section || !retryControl?.contains(section.ownerDocument.activeElement)) return;
      requestAnimationFrame(() => {
        if (section?.isConnected && section.ownerDocument.activeElement === section.ownerDocument.body) {
          section.querySelector<HTMLElement>('.qcard.answered')?.focus({ preventScroll: true });
        }
      });
    });
  };
  return <section ref={element => { section = element; }} class="stack" aria-label="Question and answer" data-question-answer={p.item.code}
    data-retry-dispatches={recoveryState()?.dispatches} data-retry-duplicates={recoveryState()?.duplicates}>
    <Show when={!unavailable()} fallback={<Empty text={readState() ?? 'Question unavailable.'} />}>
      <Show when={!answered()}><p class="muted">Addressed role · {addressed() ?? 'Unknown'}</p></Show>
      <Show when={readState()}><p role="status">{readState()}</p></Show>
      <Show when={p.item.state === 'withdrawn'}><p role="status">Withdrawn · Answering is closed.</p></Show>
      <QuestionCard code={p.item.code} question={p.item.prompt} readOnly={!editable()} typed={typed()}
        context={<For each={p.item.detail}>{text => <p>{text}</p>}</For>}
        choices={editable() ? p.item.choices.map((label, i) => ({ label, primary: i === 0 })) : []}
        draftKey={draftKey()} answering={pending()} answered={answered()} onAnswer={submit} />
      <Show when={answered()} keyed>{answer =>
        <KvRow icon="check" label="Recorded by" value={p.item.actor ?? 'Fleet operator'}
          meta={<time datetime={new Date(answer.at).toISOString()}>{exact(answer.at)}</time>} />
      }</Show>
      <Show when={p.recover && (editable() || answered())}>
        <DetailSection title="Attachments">
          <MessageFiles files={receipt() ? recoveryFiles.filter(item => receipt()!.attachments.includes(item.id)) : recoveryFiles}
            href={() => location.hash} onOpen={setOpenedFile} />
          <Show when={file()} keyed>{item =>
            <DetailSection title={item.name} action={<Button label="Close attachment" icon="x" kind="quiet" iconOnly onClick={() => setOpenedFile(undefined)} />}>
              <ArtifactView a={item} src={'data:' + item.mediaType + ',' + encodeURIComponent(item.content)}
                read={async () => new Response(item.content)} />
            </DetailSection>
          }</Show>
        </DetailSection>
      </Show>
      <Show when={p.recover && editable() && recoveryState()?.failed}>
        <p role="status">{pending() ? 'Retrying the simulated answer…' : 'Simulated failure. Your draft and attachments are still here.'}</p>
        <span ref={element => { retryControl = element; }}><Button label="Retry answer" icon="rotate-ccw" busy={!!pending()} onClick={retry} /></span>
      </Show>
      <Show when={failure() > 0}>
        <p role="status">{failure() === 1 ? 'Simulated failure. Your answer stays in the editor.' : 'Retry also failed in this fixture. Your answer stays in the editor.'}</p>
        <Button label="Retry answer" icon="rotate-ccw" onClick={() => setFailure(count => count + 1)} />
      </Show>
    </Show>
  </section>;
}

export default function Questions(p: { path: string }) {
  const url = () => questionURL(p.path);
  const inQueue = () => url().pathname.startsWith('/questions');
  const code = () => inQueue() ? url().pathname.split('/')[2] : url().searchParams.get('question') ?? '';
  const canonicalQueue = () => inQueue() && !url().searchParams.has('case');
  const samples = () => canonicalQueue() ? [...questions, questionCases[question833]!, questionCases[linkedReview.code]!, ...recipientCases]
    : questions.slice(0, Number(url().searchParams.get('case') ?? '24'));
  const offeredFixture = () => canonicalQueue() && code() === question833;
  const options = () => url().searchParams;
  const value = (key: string) => options().get(key) ?? '';
  const sort = () => value('sort') || 'asked';
  const recipients = () => canonicalQueue() && value('recipient') === 'people' ? 'people' : '';
  const chosen = () => {
    const item = questionCases[code()] ?? samples().find(item => item.code === code());
    if (!inQueue() && !item?.contextPaths?.some(entry => questionURL(entry.path).pathname === url().pathname)) return;
    return item ? { addressed: 'Preview operator', ...item } as Case : undefined;
  };
  const rows = createMemo(() => samples().filter(q => !replies()[q.code] &&
    (!recipients() || !reviewFor(q.code)?.botAddressed) &&
    (!value('project') || q.project === value('project')) && (!value('kind') || q.kind === value('kind')) &&
    (!value('q') || [q.code,q.title,q.asker,q.source].join(' ').toLowerCase().includes(value('q').trim().toLowerCase())))
    .toSorted((a,b) => sort() === '-asked' ? b.asked-a.asked : a.asked-b.asked));
  const parent = () => {
    if (!inQueue()) {
      const target = questionURL(value('state') === 'recovery' && code() === question720 ? retryRecoveryPath : detailPath(code()));
      for (const key of ['role','state']) if (value(key)) target.searchParams.set(key,value(key));
      return target.pathname + target.search;
    }
    const query = options();
    query.delete('role');
    query.delete('state');
    query.delete('offer');
    return '/questions' + (query.size ? '?' + query : '');
  };
  function filter(key: string, input: string) {
    const next = url();
    if (input) next.searchParams.set(key, input); else next.searchParams.delete(key);
    history.replaceState(history.state, '', '#' + next.pathname + next.search);
    historyChange();
  }
  const offerReason = () => offeredQuestionReadReason(options());
  const offerFocus = 'question-open-offered-result';
  const openOffer = () => bookOpenContext(offeredQuestionPath, offerFocus,
    ['.split-list', '.split-view > .detail'], { resultsLaunch: { route: p.path } });

  const detail = () => <article class="detail" data-ui="detail" data-book-arrival={inQueue() ? undefined : ""}
    tabindex={-1} aria-label={chosen()?.title ?? 'Question unavailable'}>
    <div class="pilot-detail-content stack">
      <DetailHead title={chosen()?.title ?? 'Question unavailable'} onClose={() => closeQuestionStep(parent())}
        crumb={!inQueue() ? 'Context rehearsal · ' + url().pathname.split('/').at(-1) : undefined} />
      <Show when={chosen()} keyed fallback={<Empty text="This exact question is outside the retained fixture." />}>
        {item => <>
          <Show when={!['denied', 'unavailable'].includes(value('role')) && item.recipientReview} keyed fallback={
            <Show when={item.code === linkedReview.code && !['denied', 'unavailable'].includes(value('role'))}
              fallback={<Answer item={item} role={value('role')} failure={value('state') === 'retry'} recover={item.code === question720 && ['recovery','answered'].includes(value('state'))}
                recorded={item.code === question720 && value('state') === 'answered'} />}>
              <QuestionCard code={item.code} question={item.prompt} readOnly choices={[]}
                context={<p>{linkedReview.summary} {value('role') === 'reader' ? 'Read only.' : 'Review and answer in Task Details.'}</p>} />
            </Show>
          }>
            {review => <section class="stack" data-question-recipient-review>
              <DecisionBlock question={item.prompt} askedBy={item.asker} addressedTo={item.addressed ?? 'Unknown'}
                since={item.asked} now={NOW} options={[]} typed={false}
                context={<><p>{item.detail[0]}</p><p>Routing · {review.routing}</p><p role="status">{review.authority}</p></>} />
            </section>}
          </Show>
          <Show when={item.code === question720 && inQueue() && !value('state') && (!value('role') || value('role') === 'recipient')}>
            <BookOnly><QuestionLink path={retryRecoveryPath} label="Open retry recovery fixture" focus="question-retry-recovery" /></BookOnly>
          </Show>
          <Show when={offeredFixture()}>
            <DetailSection title="Offered result">
              <Show when={!offerReason()} fallback={<Empty text={offerReason()} />}>
                <p class="muted">Eligible fixture · Synthetic Markdown</p>
                <span data-book-focus={offerFocus}>
                  <Button label={'Open ' + offeredQuestionResult.code} icon="file-text" onClick={openOffer} />
                </span>
              </Show>
            </DetailSection>
          </Show>
          <Show when={!['denied','unavailable'].includes(value('role')) && inQueue()}>
            <DetailSection title="Source">
              <EntityCode code={item.source} kind={item.sourceKind} form="code" />
              <BookOnly><For each={item.contextPaths}>{entry => <QuestionLink {...entry} focus={'question-context-' + entry.path}
                path={entry.path + (value('role') ? '&role=' + encodeURIComponent(value('role')) : '') + (value('state') ? '&state=' + encodeURIComponent(value('state')) : '')} />}</For></BookOnly>
            </DetailSection>
          </Show>
        </>}
      </Show>
    </div>
  </article>;
  return <Show when={inQueue()} fallback={detail()}>
    <ListDetail detailKey={code() || undefined} detail={code() ? detail() : undefined}
      idle={<section class="pilot-summary stack">
        <h2>Questions waiting for an answer</h2>
        <p>Unsigned design reference · Synthetic data</p>
      </section>}
      list={<>
        <header class="pilot-list-head" data-book-arrival tabindex={-1}>
          <Show when={!code() && hasQuestionOpener()}><Button label="Close Questions queue" icon="x" iconOnly kind="quiet" onClick={() => closeQuestionStep(questionsQueue)} /></Show>
          <h2>Questions</h2>
        </header>
        <Show when={!code() && rows()[0] && sort() === 'asked'}>
          <QuestionLink label={value('project') ? 'Oldest unanswered in ' + value('project') : 'Oldest unanswered in this queue'}
            path={detailPath(rows()[0].code, url())} focus="oldest-question" />
        </Show>
        <FilterBar query={value('q')} onQuery={query => filter('q',query)} placeholder="Search questions" shown={rows().length} total={samples().length}
          extra={<SortControl value={sort()} fields={[['asked','Asked',['Newest first','Oldest first']]]} onChange={next => filter('sort',next)} />}
          tools={<>
            <PickMenu label="Question type" icon="list-filter" value={value('kind')} options={[[ '', 'All types' ],['Decision','Decision'],['Acceptance','Acceptance']]} onChange={kind => filter('kind',kind)} />
            <PickMenu label="Project" icon="folder-open" value={value('project')} options={[[ '', 'All projects' ],...projects.map(project => [project.id,project.name] as [string,string])]} onChange={project => filter('project',project)} />
            <Show when={canonicalQueue()}>
              <PickMenu label="Recipient" icon="inbox" value={recipients()} options={[[ '', 'All visible' ],['people','For people · Home scope']]}
                onChange={recipient => filter('recipient',recipient)} />
            </Show>
          </>} />
        <ul class="pilot-rows" aria-label="Open questions"><For each={rows()}>{item => <li>
          <a href={'#' + detailPath(item.code,url())} class="pilot-row" data-book-focus={'question-row-' + item.code}
            aria-current={code() === item.code ? 'true' : undefined} onClick={event => {
              if (event.button || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
              event.preventDefault();
              launch(detailPath(item.code,url()), 'question-row-' + item.code);
            }}>
            <ProjectTile code={item.project} size="sm" label={item.project} />
            <span class="pilot-row-text"><span class="pilot-row-title">{item.title}</span><span class="pilot-row-meta">{item.kind} · {item.asker}{canonicalQueue() && item.code === question833 ? ' · Offered result rehearsal' : ''}{reviewFor(item.code)?.botAddressed ? ' · To a bot' : ''}</span></span>
            <span class="pilot-row-age"><Ago t={item.asked} /></span>
          </a>
        </li>}</For></ul>
        <Show when={!rows().length}><Empty text="No open questions match these filters." /></Show>
      </>} />
  </Show>;
}

const targets: Target[] = [
  { id: 'archive-pm', kind: 'pm', name: 'ARC project PM', about: 'Project discussion', project: 'ARC', avatar: { letter: 'ARC', tone: 'neutral' }, state: 'waiting' },
  { id: 'sleeping', kind: 'bot', name: 'Review bot', about: 'Asleep · Preview only', avatar: { letter: 'R', tone: 'neutral' }, state: 'asleep' },
];
const [homeTarget, setHomeTarget] = createSignal('archive-pm', { ownedWrite: true });
const [awake, setAwake] = createSignal(false, { ownedWrite: true });

export function HomeQuestions(p: { path: string }) {
  const role = () => questionURL(p.path).searchParams.get('role');
  const denied = () => ['denied','unavailable','reader'].includes(role() ?? '');
  const [status, setStatus] = createSignal('');
  const wake = () => { setAwake(true); setStatus('Simulated wake. No Fleet command was sent.'); };
  return <div class="stack pilot-detail-content" data-home-questions>
    <p class="muted">Unsigned Home rehearsal · Synthetic data</p>
    <DetailSection title="Talk to">
      <Show when={!denied()} fallback={<Empty text={role() === 'denied' ? 'Talk to access denied.' : role() === 'reader' ? 'Talk to is read only.' : 'Talk to targets unavailable.'} />}>
        <Composer draftKey={'connected-home-talk:' + homeTarget()} placeholder="Draft a message"
          target={<span data-book-focus="home-talk-target">
            <TargetPicker targets={targets} value={homeTarget()} onPick={setHomeTarget}
              onNew={() => launch(globalQuickPath, 'home-talk-target')} />
          </span>}
          onSend={async () => { setStatus('Draft kept in the preview. Nothing was sent.'); throw new Error('Simulation'); }} />
      </Show>
      <Show when={status()}><p role="status">{status()}</p></Show>
    </DetailSection>
    <Show when={!denied()}>
      <DetailSection title={awake() ? 'Ready to continue' : 'Asleep'}>
        <span>Review bot</span>
        <Show when={awake()} fallback={<Button label="Wake Review bot" icon="play" onClick={wake} />}>
          <span data-book-focus="home-continue-bot"><Button label="Continue with Review bot" icon="messages-square"
            onClick={() => launch(globalQuickPath + '&role=discuss', 'home-continue-bot')} /></span>
        </Show>
      </DetailSection>
    </Show>
    <DetailSection title="Waiting for an answer">
      <For each={[question720,question833]}>{code => <Answer item={questionCases[code]} role={role()} />}</For>
      <QuestionLink path={questionsQueue} label="Open Questions queue" focus="home-open-questions" />
      <For each={[question720,question833].flatMap(code => questionCases[code].contextPaths ?? [])}>
        {entry => <Show when={!denied()}><QuestionLink {...entry} focus={'home-context-' + entry.path}
          path={entry.path + (role() ? '&role=' + encodeURIComponent(role()!) : '')} /></Show>}
      </For>
    </DetailSection>
  </div>;
}
