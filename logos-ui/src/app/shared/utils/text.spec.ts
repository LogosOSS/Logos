import { trimEndChar, trimStartChar } from './text';

describe('text trimming', () => {
  it('removes every trailing occurrence of the character', () => {
    expect(trimEndChar('https://example.test///', '/')).toBe('https://example.test');
    expect(trimEndChar('abc==', '=')).toBe('abc');
    expect(trimEndChar('a//b', '/')).toBe('a//b');
    expect(trimEndChar('///', '/')).toBe('');
    expect(trimEndChar('', '/')).toBe('');
  });

  it('removes every leading occurrence of the character', () => {
    expect(trimStartChar('//org/repo/', '/')).toBe('org/repo/');
    expect(trimStartChar('a/', '/')).toBe('a/');
    expect(trimStartChar('//', '/')).toBe('');
  });
});
