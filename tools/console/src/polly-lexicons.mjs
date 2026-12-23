// Pure helpers for the Amazon Polly panel. Limits are those of the
// official quotas page: names [0-9A-Za-z]{1,20}, at most 40,000 characters.
export const POLLY_MAX_CONTENT = 40000;
const namePattern = /^[0-9A-Za-z]{1,20}$/;

export const lexiconNameValid = name => typeof name === 'string' && namePattern.test(name);

// Characters are counted as code points, like the service does.
export const lexiconContentLength = text => typeof text === 'string' ? [...text].length : 0;

export function lexiconPath(name) {
  if (!lexiconNameValid(name)) throw new Error('Lexicon names are 1 to 20 letters or digits.');
  return '/v1/lexicons/' + name;
}

export function lexiconCanSave(name, content) {
  const length = lexiconContentLength(content);
  return lexiconNameValid(name) && length > 0 && length <= POLLY_MAX_CONTENT;
}

// LastModified is epoch seconds on the wire.
export function lexiconModified(seconds) {
  return typeof seconds === 'number' && Number.isFinite(seconds) ? new Date(seconds * 1000).toISOString() : '';
}

export function lexiconRow(item) {
  const attributes = item?.Attributes || item?.LexiconAttributes || {};
  return {
    name: item?.Name ?? item?.Lexicon?.Name ?? '',
    alphabet: attributes.Alphabet ?? '',
    language: attributes.LanguageCode ?? '',
    lexemes: Number.isInteger(attributes.LexemesCount) ? attributes.LexemesCount : null,
    size: Number.isInteger(attributes.Size) ? attributes.Size : null,
    modified: lexiconModified(attributes.LastModified),
    arn: attributes.LexiconArn ?? ''
  };
}

export const lexiconRows = body => Array.isArray(body?.Lexicons) ? body.Lexicons.map(lexiconRow) : [];

export const voiceRow = item => ({
  id: item?.Id ?? '',
  name: item?.Name ?? '',
  gender: item?.Gender ?? '',
  language: [item?.LanguageName, item?.LanguageCode && '(' + item.LanguageCode + ')'].filter(Boolean).join(' '),
  also: Array.isArray(item?.AdditionalLanguageCodes) ? item.AdditionalLanguageCodes.join(', ') : '',
  engines: Array.isArray(item?.SupportedEngines) ? item.SupportedEngines.join(', ') : ''
});

export const voiceRows = body => Array.isArray(body?.Voices) ? body.Voices.map(voiceRow) : [];

// Every word of the filter must occur in some column as it is shown. The gender
// is matched from its beginning, because "female" contains "male".
export function filterVoices(rows, text, genderLabel = gender => gender) {
  const words = text.toLowerCase().split(/\s+/).filter(Boolean);
  return rows.filter(({gender, ...columns}) => {
    const line = Object.values(columns).join(' ').toLowerCase(), shown = genderLabel(gender).toLowerCase();
    return words.every(word => shown.startsWith(word) || line.includes(word));
  });
}

export function lexiconError(body, status) {
  return typeof body?.message === 'string' && body.message ? body.message : 'HTTP ' + status;
}
