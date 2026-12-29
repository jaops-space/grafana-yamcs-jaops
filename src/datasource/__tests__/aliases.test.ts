import { aliasesToText, aliasProblems, textToAliases } from '../config/ConfigHost';

describe('host aliases', () => {
    it('reads one instance=ID per line, ignoring blank and partial lines', () => {
        expect(textToAliases('fm1=sat-1\n\n fm2 = sat-2 \nbroken\n=x')).toEqual({ fm1: 'sat-1', fm2: 'sat-2' });
    });

    it('writes them back', () => {
        expect(aliasesToText({ fm1: 'sat-1', fm2: 'sat-2' })).toBe('fm1=sat-1\nfm2=sat-2');
        expect(aliasesToText(undefined)).toBe('');
    });

    it('accepts valid aliases', () => {
        expect(aliasProblems('fm1=sat-1\n\nfm2 = sat_2.b\n')).toEqual([]);
    });

    it('flags malformed lines and IDs that cannot name a Live channel', () => {
        expect(aliasProblems('broken\nfm1=sat/1\nfm2=a=b')).toEqual([
            'Line 1: expected instance=ID',
            'Line 2: "sat/1" may only use letters, digits, _ . and -',
            'Line 3: expected instance=ID',
        ]);
    });

    it('flags duplicate instances and duplicate IDs', () => {
        expect(aliasProblems('fm1=sat\nfm2=sat\nfm1=other')).toEqual([
            'Line 2: "sat" is already the alias of fm1',
            'Line 3: fm1 already has an alias',
        ]);
    });
});
