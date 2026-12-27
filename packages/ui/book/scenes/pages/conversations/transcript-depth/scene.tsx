import { createEffect, createSignal, onSettled, Show } from 'solid-js';
import {
  ActionMenu, Avatar, Button, Choice, Composer, DetailSection, ProjectChip, QuestionCard,
  StateDot, Thread, type ComposerChip,
} from '../../../../../src/index.ts';
import { blocks, bot, calls, now, question, subject } from './fixture.ts';

const depths = ['Quiet', 'Steps', 'Full'].map(label => ({ id: label, label }));
const efforts = ['Profile default', 'Low', 'Medium', 'High'].map(label => ({ id: label, label }));
const profiles = ['Current profile', 'Deep review'].map(label => ({ id: label, label }));
const hints: Record<string, string> = {
  Quiet: 'Group tool activity by kind.',
  Steps: 'Show each tool step and its state.',
  Full: 'Show input and output previews as steps enter view.',
};

export default function Scene(p: { path: string }) {
  const menu = () => p.path.endsWith('-menu');
  const [depth, setDepth] = createSignal('Quiet');
  const [showDepth, discloseDepth] = createSignal(false);
  const [switching, setSwitching] = createSignal(p.path.endsWith('-effort'));
  const [effort, setEffort] = createSignal(p.path.endsWith('-effort') ? 'High' : 'Profile default');
  const [pendingEffort, setPendingEffort] = createSignal(effort());
  const [profile, setProfile] = createSignal(p.path.endsWith('-effort') ? 'Deep review' : 'Current profile');
  const [handoff, setHandoff] = createSignal(false);
  const [separate, setSeparate] = createSignal(false);
  const [answer, setAnswer] = createSignal('');
  const [sent, setSent] = createSignal('');
  const [file, setFile] = createSignal<File>();
  let depthButton: HTMLElement | undefined;
  let composerRoot!: HTMLDivElement;
  const chipText = () => effort() === 'Profile default' ? 'GPT-5.5 · medium' : effort() + ' effort override';
  const switchFocus = () => queueMicrotask(() => composerRoot.querySelector<HTMLElement>('.composer-chip[data-tip="Switch profile, model or effort"]')?.focus({ preventScroll: true }));
  const openSwitch = () => { setPendingEffort(effort()); setProfile('Current profile'); setSwitching(v => !v); };
  const closeSwitch = () => { setSwitching(false); switchFocus(); };
  const chips = (): ComposerChip[] => [
    { harness: handoff() ? 'claude' : 'codex', label: handoff() ? 'Opus 4.7 · ' + chipText() : chipText(), tip: 'Switch profile, model or effort', onClick: openSwitch },
    { icon: 'shield', label: 'Workspace', tip: 'Workspace permissions' },
  ];
  const delivery = () => separate() ? 'New chat with ' + bot
    : effort() !== 'Profile default' || file() || handoff() ? 'Will queue until this run finishes'
    : 'Will steer the current run (' + subject + ')';
  const reset = () => { setDepth('Quiet'); discloseDepth(false); closeSwitch(); setEffort('Profile default'); setHandoff(false); setSeparate(false); setAnswer(''); setSent(''); setFile(undefined); };
  const depthChoice = () => <Choice label="Transcript depth" options={depths} value={depth()} onChange={setDepth} />;

  return <div class="td-workspace" data-preview-ready="transcript-depth">
    <aside class="td-list" aria-label="Conversations">
      <Button label="Winter release" kind="quiet" pressed={!separate()} onClick={() => setSeparate(false)} />
      <Button label="New conversation" icon="plus" kind="quiet" pressed={separate()} onClick={() => setSeparate(true)} />
    </aside>
    <article class="detail session-view" data-ui="detail" aria-label={separate() ? 'New conversation' : 'Winter release'}>
      <div class="sv-main">
        <header class="sv-head">
          <Avatar letter="R" />
          <h2 class="sv-name">{separate() ? 'New conversation' : 'Winter release'}</h2>
          <ProjectChip name="Release" />
          <Show when={!separate()}><StateDot state="working" /></Show>
          <span class="grow" />
          <Show when={menu() && !separate()}>
            <span ref={el => depthButton = el}>
              <Button label={depth()} icon="layers-2" kind="quiet" pressed={showDepth()} onClick={() => discloseDepth(v => !v)} />
            </span>
          </Show>
          <ActionMenu label="Actions" items={[{ label: 'Reset preview', icon: 'rotate-ccw', onClick: reset }]} />
        </header>
        <Show when={!separate()}>
          <div class="sv-meta"><span class="muted">About</span><span>{subject}</span></div>
          <div class="sv-questions" aria-label="Questions">
            <QuestionCard question={question} choices={[{ label: 'Include exports', primary: true }, { label: 'Hold exports' }]}
              onAnswer={setAnswer} answered={answer() ? { answer: answer(), at: now } : undefined} />
          </div>
          <Show when={!menu() || showDepth()}>
            <div class="sv-depth" onKeyDown={e => { if (menu() && e.key === 'Escape') { discloseDepth(false); depthButton?.querySelector('button')?.focus(); } }}>
              <span class="muted">Transcript depth</span>
              {depthChoice()}
              <Show when={menu()}><span class="muted sv-depth-hint">{hints[depth()]}</span></Show>
            </div>
          </Show>
          <div class="sv-transcript">
            <Thread quiet blocks={blocks} label="Transcript" now={now} depth={depth() === 'Full' ? 'full' : depth() === 'Steps' ? 'steps' : 'quiet'}
              loadToolCall={async id => calls[id as keyof typeof calls]} />
          </div>
        </Show>
        <Show when={separate()}><div class="grow" /></Show>
        <div ref={composerRoot} class="sv-composer">
          <Show when={switching()}>
            <DetailSection title="Switch profile, model or effort">
              <div class="td-switch" onKeyDown={e => { if (e.key === 'Escape') closeSwitch(); }}>
                <div class="sv-setting-field"><span class="muted">Profile</span><Choice label="Profile" options={profiles} value={profile()} onChange={setProfile} /></div>
                <div class="sv-setting-field"><span class="muted">Effort for next turn</span><Choice wrapLabels label="Effort for next turn" options={efforts} value={pendingEffort()} onChange={setPendingEffort} /></div>
                <div class="td-switch-actions">
                  <Show when={profile() === 'Deep review'}>
                    <span role="status">Claude · Opus 4.7 will continue in a new conversation with a summary.</span>
                  </Show>
                  <Button label="Apply" kind="primary" onClick={() => { setEffort(pendingEffort()); setHandoff(profile() === 'Deep review'); closeSwitch(); }} />
                  <Button label="Cancel" kind="quiet" onClick={closeSwitch} />
                </div>
              </div>
            </DetailSection>
          </Show>
          <div class="sv-delivery">
              <span role="status">{delivery()}</span>
              <Button kind="quiet" iconOnly={separate()} icon={separate() ? 'arrow-left' : 'plus'} label={separate() ? 'Return to current chat' : 'Start separate chat'} onClick={() => { setSeparate(!separate()); setSent(''); }} />
          </div>
          <Show when={sent()}><p role="status" class="muted">{sent()}</p></Show>
          <Composer draftKey={separate() ? 'preview-new' : 'preview-current'} placeholder="Message"
            onAttach={files => setFile(files[0])} attachments={file() ? [{ id: 'fixture-attachment', name: file()!.name, size: file()!.size, mediaType: file()!.type, state: 'ready' }] : []}
            onRemoveAttachment={() => setFile(undefined)} chips={chips()}
            onSend={async () => { setSent(handoff() ? 'Handoff queued with a conversation summary in preview.' : separate() ? 'New conversation started in preview.' : delivery().startsWith('Will queue') ? 'Message queued in preview.' : 'Message sent to the current run in preview.'); setEffort('Profile default'); setHandoff(false); setFile(undefined); }} />
        </div>
      </div>
    </article>
  </div>;
}
