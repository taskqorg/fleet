// Requirement: one invalidation rule (S9): a read is reread when the server names its operation in a change's touches and
// the change names no other entity of its request; a setting-change of another known person touches nothing here.
// Risk: a view misses a remote update, or every change rereads every mounted read.
import {test} from 'node:test';
import assert from 'node:assert/strict';
import {touchedBy,setIdentity} from '../../app/src/store.ts';
import type {Change} from '../../contracts/generated/ops.ts';
const change=(kind:Change['kind'],id:string,touches:string[],more:Partial<Change>={}):Change=>({seq:1,kind,id,op:'U',taskId:null,sessionId:null,hostId:null,touches,...more});
test('touchedBy follows the server touches and the request scope',()=>{
 setIdentity(()=>'member@fixture');
 assert.equal(touchedBy(change('task','t1',['task_page']),'task_get',{taskId:'t1'}),false,'an operation the change does not touch');
 assert.equal(touchedBy(change('task','t1',['task_get'],{taskId:'t1'}),'task_get',{taskId:'t1'}),true);
 assert.equal(touchedBy(change('question','q',['task_get'],{taskId:'t2'}),'task_get',{taskId:'t1'}),false,'another task');
 assert.equal(touchedBy(change('definition','project/b',['project_detail']),'project_detail',{projectId:'a'}),false,'a known other project');
 for(const id of ['project/a','agent/pm','project/'])assert.equal(touchedBy(change('definition',id,['project_detail']),'project_detail',{projectId:'a'}),true,id);
 for(const t of ['person:other@fixture','definition:project/a'])assert.equal(touchedBy(change('setting-change','x',['person_settings_get'],{settingTarget:t}),'person_settings_get',{}),false,t);
 for(const t of ['person:member@fixture',null,undefined,'person:'])assert.equal(touchedBy(change('setting-change','x',['person_settings_get'],{settingTarget:t}),'person_settings_get',{}),true,String(t));
 assert.equal(touchedBy(change('task','t9',['entity_card'],{taskId:'t9'}),'entity_card',{kind:'task',id:'t1'}),false,'a card of another task');
 assert.equal(touchedBy(change('session','s1',['list_membership'],{sessionId:'s1'}),'list_membership',{ids:['s2']}),false,'rows by id: none named');
 assert.equal(touchedBy(change('session','s2',['list_membership'],{sessionId:'s2'}),'list_membership',{ids:['s2']}),true);
});

test('an open questions list rereads when a task state moves or a problem changes (T-FLT-1223)',()=>{
 const inbox={state:'open',forPeople:true};
 assert.equal(touchedBy(change('task','t1',['questions_list'],{taskId:'t1',taskState:'completed'}),'questions_list',inbox),true,'a task completed');
 assert.equal(touchedBy(change('task','t1',['questions_list'],{taskId:'t1',taskState:'queued'}),'questions_list',inbox),true,'a task restarted');
 assert.equal(touchedBy(change('task','t1',['questions_list'],{taskId:'t1'}),'questions_list',inbox),false,'a task change that kept its state');
 assert.equal(touchedBy(change('problem','p1',['questions_list']),'questions_list',inbox),true,'a problem change');
 assert.equal(touchedBy(change('problem','p1',['questions_list']),'questions_list',{state:'answered'}),false,'answered questions do not follow the subject');
 assert.equal(touchedBy(change('task','t2',['questions_list'],{taskId:'t2',taskState:'failed'}),'questions_list',{state:'open',taskId:'t1'}),false,'another task');
 assert.equal(touchedBy(change('problem','p1',['questions_list']),'questions_list',{questionId:'q1',taskId:'t1'}),false,'one question by id');
 assert.equal(touchedBy(change('task','t1',['questions_list'],{taskId:'t1'}),'questions_list',{questionId:'q1',taskId:'t1'}),true,'its own task');
});

test('views that list or count open questions reread on a problem change (T-FLT-1223)',()=>{
 const p=change('problem','p1',['project_view','projects_view','session_view','entity_card']);
 assert.equal(touchedBy(p,'project_view',{projectId:'fleet'}),true,'project overview');
 assert.equal(touchedBy(p,'projects_view',{}),true,'projects screen');
 assert.equal(touchedBy(p,'session_view',{sessionId:'s1',questionSessions:['s1'],questionIds:[],questionTasks:[]}),true,'conversation screen');
 for(const kind of ['task','conversation','project'])assert.equal(touchedBy(p,'entity_card',{kind,id:'x1'}),true,kind+' card');
 assert.equal(touchedBy(p,'entity_card',{kind:'host',id:'h1'}),false,'a card without open questions');
});

test('task publishing status refreshes for its exact project delivery marker', () => {
  const scope = { projectId: 'fleet', taskId: 't1' };
  const marker = change('delivery', 'delivery-state:fleet', ['publishing_status', 'task_get', 'task_page']);
  assert.equal(touchedBy(marker, 'publishing_status', scope), true);
  assert.equal(touchedBy(marker, 'publishing_status', { ...scope, projectId: 'fleet-other' }), false);
  assert.equal(touchedBy({ ...marker, id: 'delivery-state:fleet-other' }, 'publishing_status', scope), false);
  assert.equal(touchedBy({ ...marker, id: 'delivery-pr:fleet' }, 'publishing_status', scope), false);
  assert.equal(touchedBy({ ...marker, kind: 'task' }, 'publishing_status', scope), false);
  assert.equal(touchedBy({ ...marker, touches: ['task_get'] }, 'publishing_status', scope), false);
  assert.equal(touchedBy({ ...marker, taskId: 't1' }, 'publishing_status', scope), true);
  assert.equal(touchedBy({ ...marker, taskId: 't2' }, 'publishing_status', scope), false);
  assert.equal(touchedBy(marker, 'publishing_status', { taskId: 't1' }), false);
  assert.equal(touchedBy({ ...marker, id: 'delivery-state:' }, 'publishing_status', { ...scope, projectId: '' }), false);
  assert.equal(touchedBy({ ...marker, sessionId: 's2' }, 'publishing_status', { ...scope, sessionId: 's1' }), false);
  assert.equal(touchedBy(marker, 'publishing_status', { projectId: 'fleet' }), true);
  assert.equal(touchedBy(marker, 'task_get', { taskId: 't1' }), true);
  assert.equal(touchedBy(marker, 'task_page', scope), false);
});
