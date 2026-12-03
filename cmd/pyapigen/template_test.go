// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPythonTemplateCCFiltered(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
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
			"cc_filter": {
				Name:    "cc_filter",
				Help:    "filter clients\n\tcc filter tag=foo:bar",
				SeeAlso: "use mm.miniccc.filtered_vm(vm).",
				Args:    []Arg{{Name: "filter", Optional: true}},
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
	if want := "\n        See also: use mm.miniccc.filtered_vm(vm).\n        \"\"\"\n"; !strings.Contains(string(contents), want) {
		t.Fatalf("generated docstring lacks the see-also line %q", want)
	}

	testPath := filepath.Join(dir, "test_cc_filtered.py")
	if err := os.WriteFile(testPath, []byte(ccFilteredTestScript), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(python, testPath)
	cmd.Env = append(os.Environ(), "PYTHONPATH="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cc_filtered Python test failed: %v\n%s", err, out)
	}
}

const ccFilteredTestScript = `
import threading
import warnings

import minimega


class FakeSocket:
    def __init__(self, open=True):
        self.open = open

    def fileno(self):
        return 3 if self.open else -1

    def gettimeout(self):
        return 7.5


class Recorder(minimega.minimega):
    def __init__(self):
        self.calls = []
        self._pending = minimega._Pending()
        self.moreResponses = False
        self.filter_error = ''
        self.clear_error = None
        self.stream_error = None
        self.stream_error_response = ''
        self._raise_errors = True
        self._cc_lock = threading.RLock()
        self._cc_scopes = set()
        self._quiet = threading.local()
        self._socket = FakeSocket()
        self._path = '/test/minimega'
        self._namespace = 'ns'

    def _get_response(self):
        raise AssertionError('not used')

    def cc_filter(self, f):
        self.calls.append(('filter', f))
        if self._raising() and self.filter_error:
            raise minimega.Error(self.filter_error)
        return [{'Error': self.filter_error}]

    def clear_cc_filter(self):
        self.calls.append(('clear',))
        if self.clear_error is not None:
            raise self.clear_error
        if self._raising():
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


def test_an_unexpected_cleanup_error_propagates_after_the_clear():
    # Only minimega and socket errors count as a failed cleanup; a bug is
    # not turned into a warning, and the filter is still cleared.
    mm = Recorder()
    mm.stream_error = TypeError('bug')
    try:
        with mm.cc_filtered('uuid=a'):
            mm.moreResponses = True
            raise RuntimeError('body failed')
    except TypeError as e:
        assert str(e) == 'bug'
    else:
        raise AssertionError('the unexpected error was not raised')
    assert mm.calls == [('filter', 'uuid=a'), ('stream',), ('clear',)]
    with mm.cc_filtered('uuid=b'):  # the scope was released
        pass


def test_body_exception_reports_failed_clear():
    mm = Recorder()
    mm.clear_error = minimega.Error('clear failed')
    with warnings.catch_warnings(record=True) as caught:
        warnings.simplefilter('always')
        try:
            with mm.cc_filtered('uuid=a'):
                raise RuntimeError('body failed')
        except RuntimeError as e:
            notes = getattr(e, '__notes__', None)
            assert notes is None or any('clear failed' in n for n in notes), notes
        else:
            raise AssertionError('body exception was not raised')
    assert [str(w.message) for w in caught] == [
        'cc_filtered could not clear the cc filter: clear failed'
    ], caught
    assert all(w.category is RuntimeWarning for w in caught)


def test_warnings_as_errors_keep_the_body_exception():
    mm = Recorder()
    mm.clear_error = minimega.Error('clear failed')
    with warnings.catch_warnings():
        warnings.simplefilter('error')
        try:
            with mm.cc_filtered('uuid=a'):
                raise TimeoutError('body timed out')
        except TimeoutError as e:
            notes = getattr(e, '__notes__', None)
            assert notes is None or any('clear failed' in n for n in notes), notes
        else:
            raise AssertionError('body exception was not raised')


def test_closed_connection_clears_on_new_connection():
    opened = []

    class Fresh:
        def __init__(self, path, raise_errors, debug, namespace, timeout):
            opened.append((path, raise_errors, debug, namespace, timeout))
            self.cleared = False

        def __enter__(self):
            return self

        def __exit__(self, *exc):
            opened.append('closed')

        def clear_cc_filter(self):
            opened.append('clear')
            return [{'Error': ''}]

        def _run_and_raise_response_errors(self, func):
            func()

    mm = Recorder()
    original = minimega.minimega
    minimega.minimega = Fresh
    try:
        try:
            with mm.cc_filtered('uuid=a'):
                mm._socket.open = False
                raise TimeoutError('timed out')
        except TimeoutError:
            pass
        else:
            raise AssertionError('timeout was not raised')
    finally:
        minimega.minimega = original
    assert mm.calls == [('filter', 'uuid=a')], mm.calls
    assert opened == [('/test/minimega', True, False, 'ns', 7.5), 'clear', 'closed'], opened


def test_cleanup_error_raises_inside_a_callers_except_block():
    # The block succeeds, but runs inside an except handler: the failed clear
    # must still raise, not be mistaken for the block's own exception.
    mm = Recorder()
    mm.clear_error = minimega.Error('clear failed')
    try:
        raise KeyError('handled by the caller')
    except KeyError:
        with warnings.catch_warnings():
            warnings.simplefilter('error')  # a warning here would be the bug
            try:
                with mm.cc_filtered('uuid=a'):
                    pass
            except minimega.Error as e:
                assert str(e) == 'clear failed'
            else:
                raise AssertionError('cleanup error was not raised')

if __name__ == '__main__':
    test_namespace_context_manager_still_shallow_copies()
    test_clears_on_exit_and_on_error()
    test_rejects_blank_filter()
    test_setup_error_raises_before_yield_and_clears()
    test_setup_stream_error_raises_before_yield_and_clears()
    test_setup_exception_still_clears()
    test_drains_pending_responses_before_clear()
    test_body_exception_survives_stream_and_clear_errors()
    test_cleanup_error_raises_without_body_exception()
    test_an_unexpected_cleanup_error_propagates_after_the_clear()
    test_body_exception_reports_failed_clear()
    test_warnings_as_errors_keep_the_body_exception()
    test_closed_connection_clears_on_new_connection()
    test_cleanup_error_raises_inside_a_callers_except_block()
`

func TestSeeAlsoNamesGeneratedMethods(t *testing.T) {
	// Every entry is appended to a generated docstring and must name the
	// helper, on an accessor or on the connection.
	for name, text := range seeAlso {
		if !identifier.MatchString(name) {
			t.Errorf("see-also key %q is not a method name", name)
		}
		if !strings.Contains(text, "mm.") {
			t.Errorf("see-also text of %v names no helper: %q", name, text)
		}
		if strings.Contains(text, `"""`) || strings.Contains(text, "\n") {
			t.Errorf("see-also text of %v must be one line without quotes: %q", name, text)
		}
	}
}

func TestArgType(t *testing.T) {
	for _, tc := range []struct {
		arg  Arg
		want string
	}{
		{Arg{Name: "name"}, "Arg"},
		{Arg{Name: "name", Optional: true}, "Arg | None"},
		{Arg{Name: "true_or_false", Options: []string{"true", "false"}}, `Literal["true", "false"]`},
		{Arg{Name: "a", Options: []string{"a"}, Optional: true}, "Arg | None"},
		{Arg{Name: "q", Options: []string{"q\"x", "y"}, Optional: true}, `Literal["q\"x", "y"] | None`},
	} {
		if got := argType(tc.arg); got != tc.want {
			t.Errorf("argType(%+v) = %s, want %s", tc.arg, got, tc.want)
		}
	}
}
