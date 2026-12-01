import { createSignal, onCleanup, Show } from 'solid-js';
import { Avatar, Button, Choice, DetailSection, ErrorBanner, FileButton, IdentityPicker, ProjectTile, identityColor } from '../../../../../../src/index.ts';

type Picture = { src: string; name: string };
type Appearance = { picture?: Picture; color: string | null; pattern: string | null };
type Section = 'avatar' | 'colour';

const [saved, setSaved] = createSignal<Appearance>({ color: null, pattern: null }, { ownedWrite: true });
export function savedBotAvatar(code: string) {
  if (code !== 'B-FLT-8149') return {};
  const appearance = saved();
  return { picture: appearance.picture, color: identityColor('H', appearance.color) };
}
const types = ['image/png', 'image/jpeg', 'image/webp'];
function localImage(file: File) {
  return new Promise<string>((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => typeof reader.result === 'string' ? resolve(reader.result) : reject(Error('Unreadable image'));
    reader.onerror = () => reject(Error('Unreadable image'));
    reader.readAsDataURL(file);
  });
}

export function BotAppearance(p: { name: string; editable: boolean }) {
  const [active, setActive] = createSignal<Section>();
  const [draft, setDraft] = createSignal(saved());
  const [source, setSource] = createSignal('letter');
  const [error, setError] = createSignal('');
  const [checking, setChecking] = createSignal(false);
  const [status, setStatus] = createSignal('');
  const letter = () => p.name.slice(0, 1).toUpperCase();
  const avatar = () => active() === 'avatar' ? draft() : saved();
  const colour = () => active() === 'colour' ? draft() : saved();
  let root!: HTMLDivElement;
  let returnTo: { opener: HTMLElement; shell: HTMLElement | null; pane: HTMLElement | null; shellTop: number; paneTop: number } | undefined;
  let fileRead = 0;
  let frame = 0;
  onCleanup(() => { fileRead++; cancelAnimationFrame(frame); });

  function finish(message: string) {
    const point = returnTo;
    returnTo = undefined;
    fileRead++;
    setChecking(false);
    setError('');
    setStatus(message);
    setActive(undefined);
    cancelAnimationFrame(frame);
    frame = requestAnimationFrame(() => {
      if (!point?.opener.isConnected) return;
      if (point.shell) point.shell.scrollTop = point.shellTop;
      if (point.pane) point.pane.scrollTop = point.paneTop;
      point.opener.focus({ preventScroll: true });
    });
  }

  function edit(section: Section, opener: HTMLElement) {
    if (!p.editable) return;
    if (active() === section) return finish('Draft discarded.');
    if (active()) return;
    const shell = root.closest<HTMLElement>('.shell-main');
    const pane = root.closest<HTMLElement>('[data-bot-config]');
    returnTo = { opener, shell, pane, shellTop: shell?.scrollTop ?? 0, paneTop: pane?.scrollTop ?? 0 };
    setStatus('');
    setDraft(saved());
    setSource(saved().picture ? 'image' : 'letter');
    setActive(section);
    cancelAnimationFrame(frame);
    frame = requestAnimationFrame(() => {
      const editor = root.querySelector('[data-appearance-editor]');
      const first = editor?.querySelector<HTMLElement>('[role="radio"][aria-checked="true"]')
        ?? editor?.querySelector<HTMLElement>('button');
      first?.focus();
    });
  }

  const picture = (value: Picture | undefined) => setDraft(d => ({ ...d, picture: value }));
  function selectSource(next: string) {
    fileRead++;
    setChecking(false);
    setError('');
    setSource(next);
    picture(undefined);
  }

  async function chooseFile(file: File) {
    if (!p.editable || active() !== 'avatar' || source() !== 'image') return;
    const current = ++fileRead;
    setChecking(false);
    setError('');
    picture(undefined);
    if (!types.includes(file.type) || !file.size) {
      setError('Choose a PNG, JPEG or WebP image.');
      return;
    }
    setChecking(true);
    try {
      const decoded = await createImageBitmap(file);
      decoded.close();
      const src = await localImage(file);
      if (current === fileRead) picture({ src, name: file.name });
    } catch {
      if (current === fileRead) setError('This image could not be read. Choose another image.');
    } finally {
      if (current === fileRead) setChecking(false);
    }
  }

  const avatarBlocked = () => checking() ? 'Checking the image' : source() === 'pipeline' ? 'Pipeline generation is outside this preview'
    : source() === 'image' && !draft().picture ? 'Choose a readable image' : undefined;
  function apply(section: Section) {
    if (!p.editable || active() !== section || section === 'avatar' && avatarBlocked()) return;
    setSaved(draft());
    finish(section === 'avatar' ? 'Simulated avatar applied.' : 'Simulated colour applied.');
  }

  const editButton = (section: Section) => <Show when={p.editable}>
    <span data-appearance-opener={section}>
      <Button label={'Edit ' + section} icon="pencil" kind="quiet" pressed={active() === section}
        disabledReason={active() && active() !== section ? 'Finish the current appearance edit' : undefined}
        onClick={e => edit(section, e.currentTarget as HTMLElement)} />
    </span>
  </Show>;
  const actions = (section: Section) => <div class="row fixture-actions">
    <Button label={section === 'avatar' ? 'Apply avatar' : 'Apply colour'} kind="primary"
      disabledReason={section === 'avatar' ? avatarBlocked() : undefined} onClick={() => apply(section)} />
    <Button label="Cancel" kind="quiet" onClick={() => finish('Draft discarded.')} />
  </div>;

  return <div class="stack" ref={root} data-bot-appearance aria-label="Synthetic bot appearance"
    onKeyDown={e => { if (e.key === 'Escape' && active() && !e.defaultPrevented) { e.preventDefault(); finish('Draft discarded.'); } }}>
    <p class="muted">{p.editable ? 'Appearance changes are simulated in this preview.' : 'Appearance is read only in this fixture.'}</p>
    <DetailSection title="Avatar" action={editButton('avatar')}>
      <div class="row" style={{ gap: 'var(--space-3)', 'flex-wrap': 'wrap' }} data-appearance-avatar>
        <Avatar letter={p.name} tone="neutral" size="xl" picture={avatar().picture && { src: avatar().picture!.src }} color={identityColor(letter(), avatar().color)} />
        <Avatar letter={p.name} tone="neutral" size="sm" picture={avatar().picture && { src: avatar().picture!.src }} color={identityColor(letter(), avatar().color)} />
        <Avatar letter={p.name} tone="neutral" size="md" picture={avatar().picture && { src: avatar().picture!.src }} color={identityColor(letter(), avatar().color)} />
        <Avatar letter={p.name} tone="neutral" size="lg" picture={avatar().picture && { src: avatar().picture!.src }} color={identityColor(letter(), avatar().color)} />
      </div>
      <Show when={avatar().picture} fallback={<p class="muted">Letter avatar</p>}>{file =>
        <p class="muted" style={{ 'overflow-wrap': 'anywhere' }}>{file().name}</p>
      }</Show>
      <Show when={active() === 'avatar'}>
        <div class="stack" data-appearance-editor="avatar">
          <Choice label="Avatar source" options={[{ id: 'letter', label: 'Letter' }, { id: 'image', label: 'Local image' }, { id: 'pipeline', label: 'Pipeline' }]}
            value={source()} onChange={selectSource} />
          <Show when={source() === 'image'}>
            <FileButton label="Choose image…" icon="plus" accept={types.join(',')} onFile={file => void chooseFile(file)} />
            <p class="muted">PNG, JPEG or WebP. The image stays in this preview.</p>
          </Show>
          <Show when={source() === 'pipeline'}><p class="muted">Pipeline generation is unavailable in this preview.</p></Show>
          <Show when={checking()}><p role="status">Checking image…</p></Show>
          <Show when={error()}>{message => <ErrorBanner text={message()} />}</Show>
          {actions('avatar')}
        </div>
      </Show>
    </DetailSection>
    <DetailSection title="Colour" action={editButton('colour')}>
      <div class="row" style={{ gap: 'var(--space-3)', 'flex-wrap': 'wrap' }} data-appearance-colour>
        <ProjectTile code={letter()} label={p.name + ' identity preview'} size="lg"
          color={identityColor(letter(), colour().color)} pattern={colour().pattern ?? undefined} />
        <span>{colour().color ?? 'Auto'} · {colour().pattern === 'hatch' ? 'Hatched' : 'Solid'}</span>
      </div>
      <Show when={active() === 'colour'}>
        <div class="stack" data-appearance-editor="colour">
          <IdentityPicker code={letter()} color={draft().color} pattern={draft().pattern}
            onColor={color => setDraft(d => ({ ...d, color }))} onPattern={pattern => setDraft(d => ({ ...d, pattern }))} />
          {actions('colour')}
        </div>
      </Show>
    </DetailSection>
    <p role="status" aria-live="polite" data-appearance-status>{status()}</p>
  </div>;
}
