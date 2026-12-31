// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// ccWithFilterPairSets are id=value pairs for cc_with_filter. Each set must
// reach minimega as the same pairs.
var ccWithFilterPairSets = [][]string{
	{"uuid=abc"},
	{"uuid=abc", "os=linux"},
	{"os=linux", "note=two words"},
	{"note=#b", "uuid=abc"},
	{"tag=a#b"},
	{`note=say "hi"`},
	{"note=it's"},
	{`path=C:\Users\me`},
	{"os=linux\tarch=amd64"},
	{"uuid=abc os=linux"},
	{" uuid=abc "},
	{"note="},
	{"all", "os=linux"},
	{"name=$HOME"},
}

// ccWithFilterCases returns, as JSON, each set of pairs with the filter
// argument that minimega reads back as those pairs: minimega splits the
// argument into the pairs as it splits a command into arguments.
func ccWithFilterCases(t *testing.T) string {
	t.Helper()

	type testCase struct {
		Pairs []string `json:"pairs"`
		Want  string   `json:"want"`
	}

	var cases []testCase

	for _, pairs := range ccWithFilterPairSets {
		want := minicli.Join([]string{minicli.Join(pairs)})

		// what minimega does with it
		args, err := minicli.Fields("cc with-filter " + want + " exec hostname")
		if err != nil || len(args) != 5 {
			t.Fatalf("Fields(%q) = %q, %v", want, args, err)
		}

		got, err := minicli.Fields(args[2])
		if err != nil || strings.Join(got, "\x00") != strings.Join(pairs, "\x00") {
			t.Fatalf("minimega reads %q as %q, %v, want %q", want, got, err, pairs)
		}

		cases = append(cases, testCase{Pairs: pairs, Want: want})
	}

	out, err := json.Marshal(cases)
	if err != nil {
		t.Fatal(err)
	}

	return string(out)
}

func TestPythonTemplateCCFiltered(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		testenv.Skipf(t, "python3 is not installed")
	}

	dir := t.TempDir()
	modulePath := filepath.Join(dir, "minimega.py")
	module, err := os.Create(modulePath)
	if err != nil {
		t.Fatal(err)
	}

	data := struct {
		Commands map[string]*Command
		Version  string
		Date     string
	}{
		Commands: map[string]*Command{
			"cc_exec": {
				Name: "cc_exec",
				Args: []Arg{{Name: "command"}},
				Variants: []*Variant{{
					Pattern:      "cc exec <command>...",
					TemplateArgs: []string{"\"cc\"", "\"exec\"", "command"},
					Args:         []Arg{{Name: "command"}},
				}},
			},
			"cc_send": {
				Name: "cc_send",
				Args: []Arg{{Name: "file"}},
				Variants: []*Variant{{
					Pattern:      "cc send <file>...",
					TemplateArgs: []string{"\"cc\"", "\"send\"", "file"},
					Args:         []Arg{{Name: "file"}},
				}},
			},
			"cc_filter": {
				Name: "cc_filter",
				Help: "filter clients\n\tcc filter tag=foo:bar",
				Args: []Arg{{Name: "filter", Optional: true}},
				Variants: []*Variant{{
					Pattern:      "cc filter [filter]",
					TemplateArgs: []string{"\"cc\"", "\"filter\"", "filter"},
					Args:         []Arg{{Name: "filter", Optional: true}},
				}},
			},
		},
		Version: "test",
		Date:    "test",
	}
	if err := Template.Execute(module, data); err != nil {
		t.Fatal(err)
	}
	if err := module.Close(); err != nil {
		t.Fatal(err)
	}

	contents, err := os.ReadFile(modulePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(contents), "\t") {
		t.Fatal("generated Python contains tabs")
	}

	testPath := filepath.Join(dir, "test_cc_filtered.py")
	if err := os.WriteFile(testPath, []byte(ccFilteredTestScript), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(python, testPath)
	cmd.Env = append(os.Environ(), "PYTHONPATH="+dir, "CC_WITH_FILTER_CASES="+ccWithFilterCases(t))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cc_filtered Python test failed: %v\n%s", err, out)
	}
}

const ccFilteredTestScript = `
import json
import os

import minimega


class Recorder(minimega.minimega):
    def __init__(self):
        self.calls = []
        self.moreResponses = False
        self.filter_error = ''
        self.clear_error = None
        self.stream_error = None
        self.stream_error_response = ''
        self._raise_errors = True

    def _get_response(self):
        raise AssertionError('not used')

    def cc_filter(self, f):
        self.calls.append(('filter', f))
        if self._raise_errors and self.filter_error:
            raise minimega.Error(self.filter_error)
        return [{'Error': self.filter_error}]

    def clear_cc_filter(self):
        self.calls.append(('clear',))
        if self.clear_error is not None:
            raise self.clear_error
        if self._raise_errors:
            raise AssertionError('clear_cc_filter called with raise_errors enabled')
        return [{'Error': ''}]

    def streamResponses(self):
        self.calls.append(('stream',))
        self.moreResponses = False
        if self.stream_error is not None:
            raise self.stream_error
        yield [{'Error': self.stream_error_response}]


def test_namespace_context_manager_still_shallow_copies():
    mm = Recorder()
    mm._namespace = 'outer'
    with mm.namespace('inner') as ns:
        assert ns is not mm
        assert ns._namespace == 'inner'
        assert mm._namespace == 'outer'
        assert ns.calls is mm.calls

    try:
        mm.__reduce__()
    except TypeError:
        pass
    else:
        raise AssertionError('pickle reduction was not rejected')


def test_clears_on_exit_and_on_error():
    mm = Recorder()
    with mm.cc_filtered('uuid=a', 'os=linux'):
        mm.calls.append(('body',))
    try:
        with mm.cc_filtered('uuid=b'):
            raise RuntimeError('body')
    except RuntimeError as e:
        assert str(e) == 'body'
    else:
        raise AssertionError('body exception was not raised')
    assert mm.calls == [
        ('filter', 'uuid=a os=linux'), ('body',), ('clear',),
        ('filter', 'uuid=b'), ('clear',),
    ]


def test_rejects_blank_filter():
    for args in [(), ('',), (' ', '')]:
        mm = Recorder()
        try:
            with mm.cc_filtered(*args):
                raise AssertionError('entered block')
        except ValueError:
            pass
        else:
            raise AssertionError('blank filter was accepted')
        assert mm.calls == []


def test_setup_error_raises_before_yield_and_clears():
    for raise_errors in [True, False]:
        mm = Recorder()
        mm._raise_errors = raise_errors
        mm.filter_error = 'bad filter'
        try:
            with mm.cc_filtered('bad'):
                raise AssertionError('entered block')
        except minimega.Error as e:
            assert str(e) == 'bad filter'
        else:
            raise AssertionError('filter error was not raised')
        assert mm.calls == [('filter', 'bad'), ('clear',)]


def test_setup_stream_error_raises_before_yield_and_clears():
    mm = Recorder()
    mm.moreResponses = True
    mm.stream_error_response = 'remote setup failed'
    try:
        with mm.cc_filtered('uuid=a'):
            raise AssertionError('entered block')
    except minimega.Error as e:
        assert str(e) == 'remote setup failed'
    else:
        raise AssertionError('streamed setup error was not raised')
    assert mm.calls == [('filter', 'uuid=a'), ('stream',), ('clear',)]


def test_setup_exception_still_clears():
    class FailingFilter(Recorder):
        def cc_filter(self, f):
            self.calls.append(('filter', f))
            raise minimega.Error('remote setup failed')

    mm = FailingFilter()
    try:
        with mm.cc_filtered('uuid=a'):
            raise AssertionError('entered block')
    except minimega.Error as e:
        assert str(e) == 'remote setup failed'
    else:
        raise AssertionError('setup exception was not raised')
    assert mm.calls == [('filter', 'uuid=a'), ('clear',)]


def test_drains_pending_responses_before_clear():
    mm = Recorder()
    with mm.cc_filtered('uuid=a'):
        mm.moreResponses = True
    assert mm.calls == [('filter', 'uuid=a'), ('stream',), ('clear',)]


def test_body_exception_survives_stream_and_clear_errors():
    mm = Recorder()
    mm.stream_error = minimega.Error('stream failed')
    mm.clear_error = minimega.Error('clear failed')
    try:
        with mm.cc_filtered('uuid=a'):
            mm.moreResponses = True
            raise RuntimeError('body failed')
    except RuntimeError as e:
        assert str(e) == 'body failed'
    else:
        raise AssertionError('body exception was not raised')
    assert mm.calls == [('filter', 'uuid=a'), ('stream',), ('clear',)]


def test_cleanup_error_raises_without_body_exception():
    mm = Recorder()
    mm.stream_error = minimega.Error('stream failed')
    try:
        with mm.cc_filtered('uuid=a'):
            mm.moreResponses = True
    except minimega.Error as e:
        assert str(e) == 'stream failed'
    else:
        raise AssertionError('cleanup exception was not raised')
    assert mm.calls == [('filter', 'uuid=a'), ('stream',), ('clear',)]


class Sender(minimega.minimega):
    """Records the commands that _run sends, and answers each one."""

    def __init__(self, help_text=''):
        self.sent = []
        self.moreResponses = False
        self.help_text = help_text
        self._lock = minimega.threading.Lock()
        self._raise_errors = True
        self._debug = False
        self._namespace = None

        class Socket:
            def sendall(_, msg):
                self.sent.append(minimega.json.loads(msg.decode('utf-8'))['Command'])

        self._socket = Socket()

    def _get_response(self):
        response = self.help_text if self.sent[-1] == 'help cc' else ''
        return {'More': False, 'Resp': [{'Error': '', 'Response': response}]}


def test_cc_with_filter_names_the_filter_in_each_command():
    mm = Sender()
    one = mm.cc_with_filter('uuid=abc')
    assert one is not mm
    assert mm._cc_filter is None

    one.cc_exec('hostname')
    one.cc_send('script.sh')
    mm.cc_exec('everywhere')
    assert mm.sent == [
        'cc with-filter uuid=abc exec hostname',
        'cc with-filter uuid=abc send script.sh',
        'cc exec everywhere',
    ]


def test_cc_with_filter_quotes_each_pair():
    # The cases come from minimega's own lexer: want is the argument that
    # minimega reads back as exactly these pairs.
    cases = json.loads(os.environ['CC_WITH_FILTER_CASES'])
    assert len(cases) > 10, cases

    for case in cases:
        mm = Sender()
        mm.cc_with_filter(*case['pairs']).cc_exec('hostname')
        assert mm.sent == ['cc with-filter ' + case['want'] + ' exec hostname'], (case, mm.sent)

    for filters, want in [
        (('uuid=abc', 'os=linux'), '"uuid=abc os=linux"'),
        (('os=linux', 'note=two words'), '"os=linux \\"note=two words\\""'),
        (('note=#b', 'uuid=abc'), '"\\"note=#b\\" uuid=abc"'),
        (('all',), 'all'),
    ]:
        mm = Sender()
        mm.cc_with_filter(*filters).cc_exec('hostname')
        assert mm.sent == ['cc with-filter ' + want + ' exec hostname'], mm.sent


def test_cc_with_filter_goes_inside_the_namespace():
    mm = Sender()
    with mm.namespace('exp') as ns:
        ns.cc_with_filter('uuid=abc').cc_exec('hostname')
    with mm.cc_with_filter('uuid=abc').namespace('exp') as ns:
        ns.cc_exec('hostname')
    assert mm.sent == ['namespace exp cc with-filter uuid=abc exec hostname'] * 2


def test_cc_with_filter_rejects_blank_filter():
    for args in [(), ('',), (' ', ''), ('uuid=abc', '')]:
        try:
            Sender().cc_with_filter(*args)
        except ValueError:
            pass
        else:
            raise AssertionError('blank filter was accepted')


def test_cc_with_filter_sends_only_cc_commands():
    mm = Sender()
    one = mm.cc_with_filter('uuid=abc')
    for call in [lambda: one._run('vm', 'info'), lambda: one._run('cc')]:
        try:
            call()
        except ValueError:
            pass
        else:
            raise AssertionError('a command that is not a cc subcommand was sent with a filter')
    assert mm.sent == []


def test_has_cc_with_filter_asks_once():
    mm = Sender(help_text='Usage:\n\tcc with-filter <filter> exec <command>...')
    with mm.namespace('exp') as ns:
        assert ns.cc_with_filter('uuid=abc').has_cc_with_filter() is True
    assert mm.has_cc_with_filter() is True
    assert mm.has_cc_with_filter() is True
    # the wrappers and the client share the answer
    assert mm.sent == ['help cc'], mm.sent

    old = Sender(help_text='Usage:\n\tcc exec <command>...')
    assert old.has_cc_with_filter() is False
    assert old.has_cc_with_filter() is False
    assert old.sent == ['help cc'], old.sent


def test_has_cc_with_filter_reads_only_its_own_responses():
    mm = Sender(help_text='Usage:\n\tcc with-filter <filter> exec <command>...')
    lock = mm._lock

    # Another thread of the connection sends a command with more responses
    # as soon as the probe first releases the lock.
    class Lock:
        def __enter__(_):
            lock.acquire()

        def __exit__(_, *args):
            lock.release()
            if mm.sent == ['help cc']:
                mm.sent.append('other')
                mm.moreResponses = True

    mm._lock = Lock()
    assert mm.has_cc_with_filter() is True
    assert mm.sent == ['help cc', 'other'], mm.sent
    assert mm.moreResponses is True, 'the probe read the responses of another command'


def test_has_cc_with_filter_shares_the_answer_between_threads():
    mm = Sender(help_text='Usage:\n\tcc with-filter <filter> exec <command>...')
    lock = mm._lock

    # Another thread that waits for the lock during the probe finds the answer
    # when it gets the lock.
    class Lock:
        def __enter__(_):
            lock.acquire()

        def __exit__(_, *args):
            assert mm._state['has_cc_with_filter'] is True, 'the lock was released before the answer was kept'
            lock.release()

    mm._lock = Lock()
    assert mm.has_cc_with_filter() is True
    assert mm.sent == ['help cc'], mm.sent

    # The answer arrives while this thread waits for the lock.
    late = Sender()
    late_lock = late._lock

    class LateLock:
        def __enter__(_):
            late_lock.acquire()
            late._state['has_cc_with_filter'] = True

        def __exit__(_, *args):
            late_lock.release()

    late._lock = LateLock()
    assert late.has_cc_with_filter() is True
    assert late.sent == [], late.sent


def test_copies_share_response_state():
    mm = Sender()
    one = mm.cc_with_filter('uuid=abc')
    with mm.namespace('exp') as ns:
        one.moreResponses = True
        assert mm.moreResponses is True and ns.moreResponses is True
        try:
            mm.cc_exec('hostname')
        except minimega.Error as e:
            assert str(e) == 'more responses to be read from last command'
        else:
            raise AssertionError('a command was sent before the responses of the last one were read')
        ns.moreResponses = False
        assert one.moreResponses is False
    assert mm.sent == []


def test_quote():
    for value, want in [
        ('plain', 'plain'),
        ('', '""'),
        ('two words', '"two words"'),
        ('say "hi"', '"say \\"hi\\""'),
        ("it's", '"it\'s"'),
        ('back\\slash', '"back\\\\slash"'),
        ('#hash', '"#hash"'),
        ('tab\there', '"tab\\there"'),
    ]:
        assert minimega._quote(value) == want, (value, minimega._quote(value), want)


if __name__ == '__main__':
    test_cc_with_filter_names_the_filter_in_each_command()
    test_cc_with_filter_quotes_each_pair()
    test_cc_with_filter_goes_inside_the_namespace()
    test_cc_with_filter_rejects_blank_filter()
    test_cc_with_filter_sends_only_cc_commands()
    test_has_cc_with_filter_asks_once()
    test_has_cc_with_filter_reads_only_its_own_responses()
    test_has_cc_with_filter_shares_the_answer_between_threads()
    test_copies_share_response_state()
    test_quote()
    test_namespace_context_manager_still_shallow_copies()
    test_clears_on_exit_and_on_error()
    test_rejects_blank_filter()
    test_setup_error_raises_before_yield_and_clears()
    test_setup_stream_error_raises_before_yield_and_clears()
    test_setup_exception_still_clears()
    test_drains_pending_responses_before_clear()
    test_body_exception_survives_stream_and_clear_errors()
    test_cleanup_error_raises_without_body_exception()
`
