// Golden-fixture generator for the ordered JSON model + JSON.stringify port used
// by hide-consumed.
//
//   cd <billion-context>/kernel
//   KERNEL_SRC=$PWD/src node --import tsx \
//     <relay-aggregator>/internal/acp/testdata/gen/js_json.mts \
//     > <relay-aggregator>/internal/acp/testdata/js_json.json

const rawTexts = [
  '{"b":1,"a":2}',
  '{ "a" : [1, 2.5, true, null, "x"] }',
  '{"n":1.0}',
  '{"n":1e21}',
  '{"n":1e20}',
  '{"n":1e-7}',
  '{"n":0.000001}',
  '{"n":-0}',
  '{"n":1e400}',
  '{"n":-1.5}',
  '{"frac":0.1}',
  '{"big":12345678901234567890}',
  '{"tiny":5e-324}',
  '{"s":"a\\"b\\\\c\\n\\t\\u0001"}',
  '{"s":"héllo — 中文"}',
  '{"s":"\\u2028\\u2029"}',
  '{"content":"[{\\"startId\\":\\"m1\\"}]"}',
  '{"a":1,"a":2}',
  '{"nested":{"z":1,"y":[{"k":"v"}]}}',
  "[1,2]",
  '"txt"',
  "123",
  "true",
  "null",
  '{"trailing":1} extra',
  "",
  "{",
  '{"unterminated":"x}',
];

const cases = rawTexts.map((raw) => {
  let parsedOk = true;
  let expected: string | null = null;
  try {
    expected = JSON.stringify(JSON.parse(raw));
  } catch {
    parsedOk = false;
  }
  return { raw, parsedOk, expected };
});

process.stdout.write(JSON.stringify({ cases }, null, 2) + "\n");
