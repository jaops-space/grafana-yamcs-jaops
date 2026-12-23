import React from 'react';
import { fireEvent, render, screen } from '@testing-library/react';
import ConfigHost from '../config/ConfigHost';
import { Configuration } from '../types';

function config(aliases: Record<string, string>): Configuration {
    return {
        hosts: { h1: { name: 'Yamcs', path: 'localhost:8090', authEnabled: false, discoverInstances: true, aliases } },
        endpoints: {},
    } as unknown as Configuration;
}

function renderHost(aliases: Record<string, string>) {
    const props = {
        index: 'h1',
        onChange: jest.fn(),
        removeHost: jest.fn(),
        setSecure: jest.fn(),
        getSecure: jest.fn(),
    };
    const view = render(<ConfigHost {...props} data={config(aliases)} />);
    fireEvent.click(screen.getByRole('button', { name: /edit/i }));
    const rerender = (next: Record<string, string>) => view.rerender(<ConfigHost {...props} data={config(next)} />);
    return { props, rerender };
}

const aliasBox = () => screen.getByDisplayValue(/=/) as HTMLTextAreaElement;

describe('ConfigHost aliases', () => {
    it('follows aliases changed from outside, e.g. a config import', () => {
        const { rerender } = renderHost({ fm1: 'sat-1' });
        expect(aliasBox().value).toBe('fm1=sat-1');
        rerender({ fm1: 'sat-9', fm2: 'sat-2' });
        expect(aliasBox().value).toBe('fm1=sat-9\nfm2=sat-2');
    });

    it('keeps what is typed while it says the same', () => {
        const { props, rerender } = renderHost({ fm1: 'sat-1' });
        fireEvent.change(aliasBox(), { target: { value: 'fm1 = sat-1\nfm2' } });
        expect(props.onChange).toHaveBeenLastCalledWith('h1', 'aliases', { fm1: 'sat-1' });
        rerender({ fm1: 'sat-1' });
        expect(aliasBox().value).toBe('fm1 = sat-1\nfm2');
    });

    it('shows problems with duplicate and invalid aliases', () => {
        renderHost({});
        fireEvent.change(screen.getByRole('textbox', { name: /aliases/i }), { target: { value: 'fm1=sat\nfm2=sat\nfm3=a/b' } });
        expect(screen.getByText(/"sat" is already the alias of fm1/)).toBeInTheDocument();
        expect(screen.getByText(/"a\/b" may only use/)).toBeInTheDocument();
    });
});
