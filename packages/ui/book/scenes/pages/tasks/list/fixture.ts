import { routes as contextual } from './context-fixture.ts';
import { botTasks, catalogue, contextPath, projectTasks, quickPath } from './routes.ts';

export const ledger = 'https://fleet.example.invalid/results/00000000-0000-4000-8000-000000000208';
export const resultFormatsTask = 'https://fleet.example.invalid/projects/FLT/tasks/T-FLT-8179';
export const balancingTask = 'https://fleet.example.invalid/tasks/00000000-0000-4000-8000-000000000209';
export const balancingSnapshot = 'https://fleet.example.invalid/results/00000000-0000-4000-8000-00000000020a';
export const checkpoint = 'https://fleet.example.invalid/results/00000000-0000-4000-8000-00000000020b';
export const gallery = 'https://fleet.example.invalid/api/results/00000000-0000-4000-8000-00000000020c/preview#/laboratory/button-states';

export const entries = [
  { to: quickPath, label: 'Quick Start', icon: 'messages-square', focus: 'quick' },
  { to: catalogue, label: 'Task Catalogue', icon: 'list', focus: 'catalogue' },
  { to: projectTasks, label: 'Fleet Project Tasks', icon: 'folder-open', focus: 'project-tasks' },
  { to: botTasks, label: 'HAL0 Bot Tasks', icon: 'bot', focus: 'bot-tasks' },
] as const;

export const contextualEntries = [
  { to: contextPath(contextual.task), label: 'Quick Start prototype task', icon: 'list', focus: 'context-task' },
  { to: contextPath(contextual.message), label: 'Research message', icon: 'messages-square', focus: 'context-message' },
  { to: contextPath(contextual.question), label: 'Acceptance question', icon: 'message-circle-question', focus: 'context-question' },
  { to: contextPath(contextual.question + '&fixture=long-attachment'), label: 'Long acceptance question', icon: 'message-circle-question', focus: 'context-question-long' },
  { to: contextPath(contextual.result), label: 'Image result', icon: 'file-text', focus: 'context-result' },
] as const;
