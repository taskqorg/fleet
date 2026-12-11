import { Match, Show, Switch, createMemo } from 'solid-js';
import {
  Ago, AnswerNote, Button, DetailHead, DetailSection, Empty, EntityCode, ErrorBanner, FilterBar, ListDetail, ListFrame, OfflineMarker, actor, answerChoices,
  OpenQuestion, QuestionCard, Skeleton, SortControl, StateBadge, VirtualList, catalogueRow, matchSearch, reworkAnswer,
} from '../../../packages/ui/src/index.ts';
import type { QuestionRow } from '../../../contracts/generated/ops.ts';
import { markContent } from '../content-timing.ts';
import { decisionEligibility, useAnswers } from '../answers.ts';
import { isCode } from '../codes.ts';
import { prefsRead, scopeIds } from '../prefs.ts';
import { hasWorkOrigin, useLocation, useSearch, useTalkContext, useWorkSelection } from '../router.ts';
import { useOp } from '../store.ts';
import { useSearchBox } from '../url.ts';
import { WorkReturn, workFault } from '../work-return.tsx';

const sorts = [['asked', 'Asked']] as const;
const ordinary = (q: QuestionRow) => !q.cause;

export function Questions(props: { id?: string }) {
  return <QuestionQueue detail={props.id} />;
}

function QuestionQueue(props: { detail?: string }) {
  const search = useSearch(), [, go] = useLocation();
  const params = createMemo(() => new URLSearchParams(search()));
  const query = () => params().get('q') ?? '';
  const questionClass = () => params().get('class') ?? '';
  const sort = () => params().get('sort') === 'asked' ? 'asked' : '-asked';
  const change = (key: string, value: string) => {
    const q = new URLSearchParams(params());
    if (value) q.set(key, value); else q.delete(key);
    go('/questions' + (props.detail ? '/' + encodeURIComponent(props.detail) : '') + (q.size ? '?' + q : ''), { replace: true });
  };
  const [selected, select] = useWorkSelection();
  const [text, setText] = useSearchBox(query, value => change('q', value));
  const read = useOp('questions_list', () => prefsRead.value
    ? questionClass() === 'only-you'
      ? { ...scopeIds(false), state: 'open', ownerOnly: true }
      : { ...scopeIds(), state: 'open', forPeople: true, includeFailureTriage: true }
    : null);
  markContent('/questions', read, () => read.status !== 403);
  const all = createMemo(() => {
    const base = read.data?.questions ?? [];
    return questionClass() === 'only-you' ? base : base.filter(ordinary);
  });
  const rows = createMemo(() => all().filter(q => matchSearch(query(), q.text + ' ' + (q.code ?? ''), { project: q.projectId, state: q.state }))
    .sort((a, b) => (sort() === 'asked' ? 1 : -1) * a.askedAt.localeCompare(b.askedAt)));
  const error = () => workFault('Questions', read.status);
  return <>{hasWorkOrigin() && !props.detail && <WorkReturn parent="/home" />}
  <ListDetail detailKey={props.detail} detail={props.detail ? <Show when={props.detail} keyed>{id => <QuestionDetail id={id} />}</Show> : undefined} list={<ListFrame pending={!read.data && !read.error} bar={
    <FilterBar query={text()} onQuery={setText} placeholder="Search questions" shown={rows().length} total={all().length}
      tools={<><SortControl value={sort()} fields={sorts} onChange={value => change('sort', value)} /><OfflineMarker state={read.state} now={Date.now()} /></>} />
  }>
    <Switch fallback={<Skeleton rows={6} />}>
      <Match when={read.error && (!read.data || read.status === 403)}>
        <ErrorBanner text={error().text} onRetry={error().retry ? read.reload : undefined} />
      </Match>
      <Match when={read.data}>
        <Show when={rows().length} fallback={<Empty text={query() ? 'No questions match this search.' : 'No open questions.'} />}>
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
  const read = useOp('questions_list', () => id() ? { questionId: id()! } : null);
  const answers = useAnswers(read.reload);
  const q = createMemo(() => id() && read.status !== 403 && read.status !== 404 ? read.data?.questions[0] : undefined);
  const eligibility = () => decisionEligibility(read, q()?.answerEligibility);
  const recipientBot = () => q()?.addressedTo?.startsWith('bot:') ? q()?.addressedTo?.slice(4) : undefined;
  const bot = useOp('bot_get', () => recipientBot() ? { botId: recipientBot()! } : null);
  useTalkContext(() => q() ? { project: q()?.projectId } : undefined);
  const failed = () => resolved.error ? resolved : read.error ? read : undefined;
  const error = () => workFault('Question', failed() ? failed()!.status : 404);
  return <>
    <WorkReturn parent="/questions" />
    <article class="detail" data-ui="detail" aria-label="Question" tabindex={-1}>
      <DetailHead title={q()?.text.split("\n", 1)[0] || "Question"} />
      <Switch fallback={<Skeleton rows={3} />}>
        <Match when={!q() && (failed() || read.data || (resolved.data && !id()))}>
          <ErrorBanner text={error().text} onRetry={error().retry ? failed()?.reload : undefined} />
        </Match>
        <Match when={q()}>{row => <>
          <OfflineMarker state={read.state} now={Date.now()} />
          <Show when={row().addressedTo}>{recipient => <p class="muted">Addressed to <Show when={recipient().startsWith('bot:')} fallback={actor(recipient())}>
            {bot.status === 403 || bot.status === 404 ? 'Assigned bot' : bot.data?.bot.settings.name ?? 'Assigned bot'}
          </Show></p>}</Show>
          <Switch>
            <Match when={row().state === 'open'}>
              <OpenQuestion q={{ ...row(), answerEligibility: eligibility() }} answers={answers} showImages evidenceAfterAnswer hideNote />
              <Show when={eligibility() === 'unknown' && read.error}>
                <ErrorBanner text="The decision could not be refreshed." onRetry={read.reload} />
              </Show>
            </Match>
            <Match when={row().state === 'answered'}>
              <QuestionCard code={row().code} questionId={row().id} question={row().text} choices={answerChoices(row())}
                artifactIds={row().artifactIds} evidenceAfterAnswer choiceCard={row().choiceCard}
                answered={{ answer: row().answer ?? '', at: Date.parse(row().answeredAt ?? ''), by: actor(row().answeredBy), reworkNote: row().reworkNote, answerDelivery: row().answerDelivery ?? 'delivery state unavailable' }} />
            </Match>
            <Match when={true}>
              <QuestionCard code={row().code} questionId={row().id} question={row().text} choices={[]}
                artifactIds={row().artifactIds} choiceCard={row().choiceCard} readOnly showImages />
              <p>Question withdrawn.</p>
            </Match>
          </Switch>
          <AnswerNote answers={answers} id={row().id}
            readOnly={row().state !== 'open' || !['eligible', 'rework-only'].includes(eligibility())}
            retryOnly={eligibility() === 'rework-only' ? reworkAnswer(row().kind) : undefined}
            blockedAnswers={row().blockedAnswers} />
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
