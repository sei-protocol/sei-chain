// SPDX-License-Identifier: MIT
pragma solidity ^0.8.0;

address constant POINTERVIEW_PRECOMPILE_ADDRESS = 0x000000000000000000000000000000000000100A;

IPointerview constant POINTERVIEW_CONTRACT = IPointerview(POINTERVIEW_PRECOMPILE_ADDRESS);

interface IPointerview {
    function getNativePointer(
        string memory token
    ) view external returns (address addr, uint16 version, bool exists);

    /// @notice Reverts with "pointers to and from CW20, CW721 and CW1155 contracts are retired"
    function getCW20Pointer(
        string memory cwAddr
    ) view external returns (address addr, uint16 version, bool exists);

    /// @notice Reverts with "pointers to and from CW20, CW721 and CW1155 contracts are retired"
    function getCW721Pointer(
        string memory cwAddr
    ) view external returns (address addr, uint16 version, bool exists);

    /// @notice Reverts with "pointers to and from CW20, CW721 and CW1155 contracts are retired"
    function getCW1155Pointer(
        string memory cwAddr
    ) view external returns (address addr, uint16 version, bool exists);
}
