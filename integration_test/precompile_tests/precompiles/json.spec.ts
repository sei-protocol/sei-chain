/**
 * json precompile (0x…1003) — retirement assertion.
 *
 * The json precompile is retired: every method unconditionally reverts with
 * "json precompile is retired", followed by a pointer to docs.sei.io for parsing
 * JSON in the calling contract. Like the oracle, authz and p256 precompiles it
 * returns REAL Error(string) revert data, so the reason is visible directly in
 * eth_call errors — this spec pins that too. Every input is one the precompile
 * parsed, so each revert is the retirement rather than a rejected document.
 *
 * One ordering nuance: the non-payable check runs BEFORE the retirement
 * revert, so a value-bearing call reverts WITHOUT the retirement reason.
 */
import { ethers } from 'ethers';
import { expect } from 'chai';
import { seiRpc, rawSei } from '../utils/chainUtils';
import { EvmAccount } from '../utils/evmUtils';
import {
    PRECOMPILE_ADDRESSES,
    PRECOMPILE_CALLER_ABI,
    precompileInterface,
    getVmError,
} from '../utils/precompileUtils';
import { readRuntimeState, RuntimeState } from '../utils/testUtils';

const RETIRED = /json precompile is retired/;

const bytes = (s: string): Uint8Array => ethers.toUtf8Bytes(s);

describe('json precompile (0x1003)', function () {
    this.timeout(120 * 1000);

    const provider = seiRpc();
    const jsonIface = precompileInterface('json');
    const calls: Record<string, string> = {
        extractAsBytes: jsonIface.encodeFunctionData('extractAsBytes', [
            bytes('{"key":"value"}'),
            'key',
        ]),
        extractAsBytesList: jsonIface.encodeFunctionData('extractAsBytesList', [
            bytes('{"key":["1","2"]}'),
            'key',
        ]),
        extractAsUint256: jsonIface.encodeFunctionData('extractAsUint256', [
            bytes('{"key":"12345"}'),
            'key',
        ]),
        extractAsBytesFromArray: jsonIface.encodeFunctionData('extractAsBytesFromArray', [
            bytes('["1"]'),
            0,
        ]),
    };

    let runtime: RuntimeState;
    let admin: EvmAccount;

    const expectRetired = async (data: string, to: string = PRECOMPILE_ADDRESSES.json) => {
        const envelope = await rawSei('eth_call', [{ to, data }, 'latest']);
        expect(envelope.error, 'retired method must revert').to.not.equal(undefined);
        expect(envelope.error!.message, 'retirement reason surfaces in eth_call').to.match(RETIRED);
    };

    before(() => {
        runtime = readRuntimeState();
        admin = EvmAccount.fromMnemonic(runtime.funded.adminMnemonic, provider);
    });

    describe('error handling (retirement)', () => {
        for (const [method, data] of Object.entries(calls)) {
            it(`${method} reverts with the retirement reason`, async () => {
                await expectRetired(data);
            });
        }

        it('a value-bearing call reverts on the non-payable check, without the retirement reason', async () => {
            const envelope = await rawSei('eth_call', [
                {
                    from: admin.address,
                    to: PRECOMPILE_ADDRESSES.json,
                    data: calls.extractAsBytes,
                    value: '0x1',
                },
                'latest',
            ]);
            expect(envelope.error, 'value-bearing call must revert').to.not.equal(undefined);
            expect(envelope.error!.message).to.match(/execution reverted|revert/i);
            expect(
                envelope.error!.message,
                'the non-payable check fires before the retirement revert',
            ).to.not.match(RETIRED);
        });

        it('a mined tx fails with the retirement reason in its VmError', async () => {
            const tx = await admin.wallet.sendTransaction({
                to: PRECOMPILE_ADDRESSES.json,
                data: calls.extractAsBytes,
                gasLimit: 200_000,
            });
            const receipt = await tx.wait().catch((e: any) => e.receipt);
            expect(receipt.status, 'tx must fail').to.equal(0);
            expect(await getVmError(receipt.hash)).to.match(RETIRED);
        });
    });

    describe('dispatch semantics (via PrecompileCaller)', () => {
        it('the retirement reason bubbles through CALL, STATICCALL and DELEGATECALL', async () => {
            const callerIface = new ethers.Interface(PRECOMPILE_CALLER_ABI as unknown as string[]);
            for (const fn of ['callTarget', 'staticcallTarget', 'delegatecallTarget']) {
                await expectRetired(
                    callerIface.encodeFunctionData(fn, [PRECOMPILE_ADDRESSES.json, calls.extractAsBytes]),
                    runtime.contracts.precompileCaller,
                );
            }
        });
    });
});
