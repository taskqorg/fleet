import { Button } from '../../../../../../src/index.ts';
import { bookOpenContext, readBookPath } from '../routes.ts';
import { botTalk, botTalkOrigin, newBotFocus, newBotPath } from './paths.ts';

export function TalkToBot(p: { scope: keyof typeof botTalk }) {
  const target = () => botTalk[p.scope];
  return <span data-book-focus={target().focus}>
    <Button label="Talk to it" icon="messages-square" onClick={() => {
      const from = readBookPath();
      if (botTalkOrigin(from) === target()) bookOpenContext(target().conversation, target().focus,
        ['[data-task-scroll]', '.draft-vl .vl', '[data-bot-config]'], { botTalkOrigin: from });
    }} />
  </span>;
}
export function NewBotLauncher() {
  return <span data-book-focus={newBotFocus}>
    <Button label="New bot" icon="plus" kind="primary" onClick={() => bookOpenContext(newBotPath, newBotFocus)} />
  </span>;
}
