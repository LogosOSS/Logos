import { NgTemplateOutlet } from '@angular/common';
import { ChangeDetectionStrategy, Component, computed, input } from '@angular/core';
import { TumAetUiAccordionComponent, TumAetUiAccordionPanelComponent } from '@tumaet/ui-angular';
import { AgentMessage } from '../../shared/models/agent.model';

@Component({
  selector: 'app-session-messages',
  templateUrl: './session-messages.html',
  styleUrl: './session-messages.scss',
  imports: [NgTemplateOutlet, TumAetUiAccordionComponent, TumAetUiAccordionPanelComponent],
  changeDetection: ChangeDetectionStrategy.OnPush,
})
export class SessionMessagesComponent {
  readonly source = input.required<AgentMessage[]>({ alias: 'messages' });
  readonly active = input.required<boolean>();
  readonly messages = computed(() =>
    this.source().map(message => {
      const blocks = messageBlocks(message.text);
      const first = blocks.find(block => block.kind !== 'code');
      const preview = (first && ('text' in first ? first.text : first.items[0]) || 'Code output')
        .replace(/\s+/g, ' ').trim();
      return {
        ...message,
        blocks,
        label: message.actor === 'main' ? 'Agent' : 'Subagent · ' + message.actor.slice(6),
        compact: message.text.length > 440 || message.text.split('\n').length > 8,
        preview: preview.length > 100 ? preview.slice(0, 100).trimEnd() + '…' : preview,
      };
    }),
  );
}

type MessageBlock =
  | { kind: 'paragraph' | 'code'; text: string }
  | { kind: 'ul' | 'ol'; items: string[]; start: number };

/** A code fence line: up to three spaces, then a run of three or more backticks or tildes. */
function codeFence(line: string): { run: string; info: string } | null {
  let start = 0;
  while (start < 3 && line[start] === ' ') start++;
  const marker = line[start];
  if (marker !== '`' && marker !== '~') return null;
  let end = start;
  while (line[end] === marker) end++;
  return end - start < 3 ? null : { run: line.slice(start, end), info: line.slice(end) };
}

/** Interpret block boundaries only. Templates interpolate all content as plain text. */
function messageBlocks(text: string): MessageBlock[] {
  const blocks: MessageBlock[] = [];
  const lines = text.replace(/\r\n?/g, '\n').split('\n');
  const bullet = /^(?:([-+*])|(\d{1,9})[.)])\s(.*)$/;
  let i = 0;
  while (i < lines.length) {
    const line = lines[i++];
    if (!line.trim()) continue;
    const opening = codeFence(line);
    if (opening) {
      const code: string[] = [];
      while (i < lines.length) {
        const content = lines[i++];
        const end = codeFence(content);
        if (end && end.run[0] === opening.run[0] && end.run.length >= opening.run.length && !end.info.trim()) break;
        code.push(content);
      }
      blocks.push({ kind: 'code', text: code.join('\n') });
      continue;
    }
    const item = bullet.exec(line);
    if (item) {
      const kind = item[1] ? 'ul' : 'ol';
      const items = [item[3].trimStart()];
      while (i < lines.length) {
        const next = bullet.exec(lines[i]);
        if (next && (next[1] ? 'ul' : 'ol') === kind) {
          items.push(next[3].trimStart());
        } else if (/^\s+\S/.test(lines[i]) && !codeFence(lines[i])) {
          items[items.length - 1] += '\n' + lines[i];
        } else break;
        i++;
      }
      blocks.push({ kind, items, start: Number(item[2] ?? 1) });
      continue;
    }
    const paragraph = [line];
    while (i < lines.length && lines[i].trim() && !codeFence(lines[i]) && !bullet.test(lines[i])) {
      paragraph.push(lines[i++]);
    }
    blocks.push({ kind: 'paragraph', text: paragraph.join('\n') });
  }
  return blocks;
}
