import { Match, Show, Switch, createMemo } from 'solid-js';
import {
  Ago, Button, DetailHead, DetailSection, Empty, EntityCode, ErrorBanner, FilterBar, ListDetail, ListFrame, OfflineMarker, answerChoices,
  OpenQuestion, QuestionCard, Skeleton, SortControl, StateBadge, VirtualList, catalogueRow, matchSearch,
} from '../../../packages/ui/src/index.ts';
import { markContent } from '../content-timing.ts';
import { decisionEligibility, useAnswers } from '../answers.ts';
import { inboxRequest, inboxQuestion } from '../nav-counts.ts';
import { isCode } from '../codes.ts';
import { prefs, prefsRead, scopeIds } from '../prefs.ts';
import { hasWorkOrigin, useLocation, useSearch, useTalkContext, useWorkSelection } from '../router.ts';
import { useOp } from '../store.ts';
import { useSearchBox } from '../url.ts';
import { problemPath } from './problem-signals.ts';
import { WorkReturn, workFault } from '../work-return.tsx';

const sorts = [['asked', 'Asked']] as const;

export function Questions(props: { id?: string }) {
  return <QuestionQueue detail={props.id} />;
}

function QuestionQueue(props: { detail?: string }) {
  const search = useSearch(), [, go] = useLocation();
  const params = createMemo(() => new URLSearchParams(search()));
  const query = () => params().get('q') ?? '';
  const questionClass = () => params().get('class') ?? '';
  const outside = () => params().get('scope') === 'outside';
  const sort = () => params().get('sort') === 'asked' ? 'asked' : '-asked';
  const change = (key: string, value: string) => {
    const q = new URLSearchParams(params());
    if (value) q.set(key, value); else q.delete(key);
    go('/questions' + (props.detail ? '/' + encodeURIComponent(props.detail) : '') + (q.size ? '?' + q : ''), { replace: true });
  };
  const [selected, select] = useWorkSelection();
  const [text, setText] = useSearchBox(query, value => change('q', value));
  const me = useOp('me', {});
  const read = useOp('questions_list', () => prefsRead.value
    ? questionClass() === 'only-you'
      ? { ...scopeIds(false), state: 'open', ownerOnly: true, includeEligibility: false }
      : inboxRequest()
    : null);
  markContent('/questions', read, () => read.status !== 403);
  const all = createMemo(() => {
    const base = read.data?.questions ?? [];
    return questionClass() === 'only-you' && !outside() ? base : base.filter(q => inboxQuestion(q, outside()));
  });
  const rows = createMemo(() => all().filter(q => matchSearch(query(), q.text + ' ' + (q.code ?? ''), { project: q.projectId, state: q.state }))
    .sort((a, b) => (sort() === 'asked' ? 1 : -1) * a.askedAt.localeCompare(b.askedAt)));
  const error = () => workFault('Questions', read.status);
  return <>{hasWorkOrigin() && !props.detail && <WorkReturn parent="/live" />}
  <ListDetail detailKey={props.detail} detail={props.detail ? <Show when={props.detail} keyed>{id => <QuestionDetail id={id} />}</Show> : undefined} list={<ListFrame pending={!read.data && !read.error} bar={
    <>
    <Show when={outside()}>
      <div class="detail-h"><b>Outside focus</b><Button label="In focus" kind="quiet" onClick={() => change('scope', '')} /></div>
    </Show>
    <Show when={me.data?.owner && !outside()}>
      <Button label={questionClass() === 'only-you' ? 'Open questions' : 'Only you'} kind="quiet"
        onClick={() => change('class', questionClass() === 'only-you' ? '' : 'only-you')} />
    </Show>
    <FilterBar query={text()} onQuery={setText} placeholder="Search questions" shown={rows().length} total={all().length}
      tools={<><SortControl value={sort()} fields={sorts} onChange={value => change('sort', value)} /><OfflineMarker state={read.state} now={Date.now()} /></>} />
    </>
  }>
    <Switch fallback={<Skeleton rows={6} />}>
      <Match when={read.error && (!read.data || read.status === 403)}>
        <ErrorBanner text={error().text} onRetry={error().retry ? read.reload : undefined} />
      </Match>
      <Match when={read.data}>
        <Show when={rows().length} fallback={<Empty text={query() ? 'No questions match this search.' : outside() ? 'No open questions outside focus.' : 'No open questions.'} />}>
          <VirtualList items={rows()} getKey={q => q.id} rowHeight={catalogueRow()} follow="top" fill
            label="Open questions" columns="1.25rem minmax(0,1fr) auto" keepRowFocus
            rowClass={q => selected() === q.id ? 'sel' : ''}
            rowProps={q => ({ 'aria-selected': selected() === q.id ? 'true' : 'false' })}
            render={q => <>
              <span role="gridcell"><StateBadge family="question" state="open" compact /></span>
              <span role="gridcell" class="tt">
                <Button label={q.text} name={q.code ? q.code + ' · ' + q.text : undefined} kind="quiet" rowLink cls="title"
                  onClick={() => { select(q.id); go('/questions/' + encodeURIComponent(q.code ?? q.id) + (params().size ? '?' + params() : '')); }} />
                <Show when={q.code}><EntityCode kind="question" id={q.id} code={q.code} form="code" cls="id" /></Show>
              </span>
              <span role="gridcell"><Ago t={Date.parse(q.askedAt)} /></span>
            </>} />
        </Show>
      </Match>
    </Switch>
  </ListFrame>} idle={<Empty text="Open questions for the current project scope." />} />
  </>;
}

function QuestionDetail(props: { id: string }) {
  const [, go] = useLocation();
  const named = () => isCode(props.id);
  const resolved = useOp('entity_resolve', () => named() ? { code: props.id } : null);
  const id = () => {
    if (!named()) return props.id;
    if (resolved.status === 403 || resolved.status === 404) return undefined;
    return resolved.data?.type === 'Q' ? resolved.data.id : undefined;
  };
  const read = useOp('questions_list', () => id() ? { questionId: id()!, includeEligibility: true } : null);
  const answers = useAnswers(read.reload);
  const q = createMemo(() => id() && read.status !== 403 && read.status !== 404 ? read.data?.questions[0] : undefined);
  const problem = useOp('problem_get', () => {
    const cause = q()?.cause;
    return typeof cause === 'string' && cause ? { cause } : null;
  });
  const eligibility = () => decisionEligibility(read, q()?.answerEligibility);
  const recipientBot = () => q()?.addressedTo?.startsWith('bot:') ? q()?.addressedTo?.slice(4) : undefined;
  const bot = useOp('bot_get', () => recipientBot() ? { botId: recipientBot()! } : null);
  useTalkContext(() => q() ? { project: q()?.projectId } : undefined);
  const failed = () => resolved.error ? resolved : read.error ? read : undefined;
  const error = () => workFault('Question', failed() ? failed()!.status : 404);
  return <>
    <WorkReturn parent="/questions" />
    <article class="detail" data-ui="detail" data-question-detail aria-label="Question" tabindex={-1}>
      <DetailHead title={q()?.text.split("\n", 1)[0] || "Question"} />
      <Switch fallback={<Skeleton rows={3} />}>
        <Match when={!q() && (failed() || read.data || (resolved.data && !id()))}>
          <ErrorBanner text={error().text} onRetry={error().retry ? failed()?.reload : undefined} />
        </Match>
        <Match when={q()}>{row => <>
          <OfflineMarker state={read.state} now={Date.now()} />
          <Show when={row().addressedTo}>{recipient => <p class="muted">Addressed to <Show when={recipient().startsWith('bot:')} fallback={recipient()}>
            {bot.status === 403 || bot.status === 404 ? 'Assigned bot' : bot.data?.bot.settings.name ?? 'Assigned bot'}
          </Show></p>}</Show>
          <Show when={problem.data?.problem}>{p =>
            <Button label="Open problem" icon="circle-alert" onClick={() => go(problemPath(p().code), { retainSource: true })} />
          }</Show>
          <Switch>
            <Match when={row().state === 'open'}>
              <OpenQuestion q={{ ...row(), answerEligibility: eligibility() }} answers={answers} showImages evidenceAfterAnswer receiptTimeZone={prefs.value.timezone} />
              <Show when={eligibility() === 'unknown' && read.error}>
                <ErrorBanner text="The decision could not be refreshed." onRetry={read.reload} />
              </Show>
            </Match>
            <Match when={row().state === 'answered'}>
              <QuestionCard code={row().code} questionId={row().id} question={row().text} choices={answerChoices(row())}
                artifactIds={row().artifactIds} evidenceAfterAnswer choiceCard={row().choiceCard}
                detailTitle={row().text.split("\n", 1)[0]} receiptTimeZone={prefs.value.timezone}
                answered={{ answer: row().answer ?? '', at: Date.parse(row().answeredAt ?? ''), by: row().answeredBy ?? undefined, reworkNote: row().reworkNote, answerReceipt: row().answerReceipt, answerDelivery: row().answerDelivery ?? 'delivery state unavailable' }} />
            </Match>
            <Match when={true}>
              <QuestionCard code={row().code} questionId={row().id} question={row().text} choices={[]}
                artifactIds={row().artifactIds} choiceCard={row().choiceCard} readOnly showImages />
              <p>Question withdrawn.</p>
            </Match>
          </Switch>
          <Show when={row().taskId || row().sessionId}><DetailSection title="Source">
            <Show when={row().taskId}>{task => <Button label="Open task" name="Open related task" icon="list" onClick={() => go('/tasks/' + encodeURIComponent(task()), { retainSource: true })} />}</Show>
            <Show when={row().sessionId}>{session =>
              <Button label="Open conversation" name="Open related conversation" icon="messages-square" onClick={() => go('/conversations/' + encodeURIComponent(session()))} />
            }</Show>
          </DetailSection></Show>
        </>}</Match>
      </Switch>
    </article>
  </>;
}
